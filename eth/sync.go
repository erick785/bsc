// Copyright 2015 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package eth

import (
	"errors"
	"math/big"
	"math/rand"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/eth/downloader"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/log"
)

const (
	forceSyncCycle      = 10 * time.Second // Time interval to force syncs, even if few peers are available
	defaultMinSyncPeers = 5                // Amount of peers desired to start syncing
)

// syncTransactions starts sending all currently pending transactions to the given peer.
func (h *handler) syncTransactions(p *eth.Peer) {
	var hashes []common.Hash
	for _, batch := range h.txpool.Pending(txpool.PendingFilter{BlobTxs: false}) {
		for _, tx := range batch {
			hashes = append(hashes, tx.Hash)
		}
	}
	if len(hashes) == 0 {
		return
	}
	p.AsyncSendPooledTransactionHashes(hashes)
}

// syncVotes starts sending all currently pending votes to the given peer.
func (h *handler) syncVotes(p *bscPeer) {
	votes := h.votepool.GetVotes()
	if len(votes) == 0 {
		return
	}
	p.AsyncSendVotes(votes)
}

// chainSyncer coordinates blockchain sync components.
type chainSyncer struct {
	handler     *handler
	force       *time.Timer
	forced      bool // true when force timer fired
	warned      time.Time
	peerEventCh chan struct{}
	round       syncRound
	doneCh      chan []string // non-nil when sync is running
}

// A round keeps the order of untried peers across batches. Only the sync loop
// mutates it. A canceled competitor keeps its place if the winner later stalls.
type syncRound struct {
	pending []string
	failed  map[string]bool
}

func (r *syncRound) batch(connected map[string]*eth.Peer, best string) []string {
	initial := r.failed == nil
	if initial {
		r.failed = make(map[string]bool)
	}
	queued := make(map[string]bool, len(connected))
	r.pending = slices.DeleteFunc(r.pending, func(id string) bool {
		if _, ok := connected[id]; !ok || r.failed[id] {
			return true
		}
		queued[id] = true
		return false
	})
	start := len(r.pending)
	for id := range connected {
		if !queued[id] && !r.failed[id] {
			r.pending = append(r.pending, id)
		}
	}
	added := r.pending[start:]
	rand.Shuffle(len(added), func(i, j int) { added[i], added[j] = added[j], added[i] })
	if initial {
		if i := slices.Index(r.pending, best); i >= 0 {
			r.pending[0], r.pending[i] = r.pending[i], r.pending[0]
		}
	}
	if len(r.pending) < 2 {
		return slices.Clone(r.pending)
	}
	return []string{r.pending[0], r.pending[1+rand.Intn(len(r.pending)-1)]}
}

// chainSyncOp is a scheduled sync operation.
type chainSyncOp struct {
	mode downloader.SyncMode
	peer *eth.Peer
	td   *big.Int
	head common.Hash
}

// newChainSyncer creates a chainSyncer.
func newChainSyncer(handler *handler) *chainSyncer {
	return &chainSyncer{
		handler:     handler,
		peerEventCh: make(chan struct{}, 10),
	}
}

// handlePeerEvent notifies the syncer about a change in the peer set.
// This is called for new peers and every time a peer announces a new
// chain head.
func (cs *chainSyncer) handlePeerEvent() bool {
	select {
	case cs.peerEventCh <- struct{}{}:
		return true
	case <-cs.handler.quitSync:
		return false
	}
}

// loop runs in its own goroutine and launches the sync when necessary.
func (cs *chainSyncer) loop() {
	defer cs.handler.wg.Done()

	cs.handler.blockFetcher.Start()
	cs.handler.txFetcher.Start()
	defer cs.handler.blockFetcher.Stop()
	defer cs.handler.txFetcher.Stop()
	defer cs.handler.downloader.Terminate()

	// The force timer lowers the peer count threshold down to one when it fires.
	// This ensures we'll always start sync even if there aren't enough peers.
	cs.force = time.NewTimer(forceSyncCycle)
	defer cs.force.Stop()

	for {
		if batch := cs.nextSyncBatch(); len(batch) > 0 {
			cs.startSync(batch)
		}
		select {
		case <-cs.peerEventCh:
			// Peer information changed, recheck.
		case failed := <-cs.doneCh:
			cs.doneCh = nil
			if len(failed) == 0 {
				cs.round = syncRound{}
			} else {
				for _, id := range failed {
					cs.round.failed[id] = true
				}
			}
			cs.force.Reset(forceSyncCycle)
			cs.forced = false
		case <-cs.force.C:
			cs.forced = true

		case <-cs.handler.quitSync:
			// Disable all insertion on the blockchain. This needs to happen before
			// terminating the downloader because the downloader waits for blockchain
			// inserts, and these can take a long time to finish.
			cs.handler.chain.InterruptInsert(true)
			cs.handler.downloader.Terminate()
			if cs.doneCh != nil {
				<-cs.doneCh
			}
			return
		}
	}
}

// nextSyncBatch picks sources only when the local chain needs to sync.
func (cs *chainSyncer) nextSyncBatch() []*chainSyncOp {
	if cs.doneCh != nil {
		return nil // Sync already running
	}
	// Ensure we're at minimum peer count.
	minPeers := defaultMinSyncPeers
	if cs.forced || cs.round.failed != nil {
		minPeers = 1
	} else if minPeers > cs.handler.maxPeers {
		minPeers = cs.handler.maxPeers
	}
	if cs.handler.peers.len() < minPeers {
		return nil
	}
	// We have enough peers, pick the one with the highest TD, but avoid going
	// over the terminal total difficulty. Above that we expect the consensus
	// clients to direct the chain head to sync to.
	peers, peer := cs.handler.peers.syncPeers()
	if peer == nil {
		return nil
	}
	mode, ourTD := cs.modeAndLocalHead()
	op := peerToSyncOp(mode, peer)
	log.Info("[DL-ATTACK-EXP] sync_candidate", "peer", peer.ID(), "head", op.head, "td", op.td, "localTD", ourTD, "synced", cs.handler.acceptTxs.Load())
	if op.td.Cmp(ourTD) <= 0 {
		cs.round = syncRound{}
		if !cs.handler.acceptTxs.Load() {
			// Occurs only during a quick restart.
			cs.handler.acceptTxs.Store(true)
			log.Info("Enable transaction acceptance for already in sync.")
		}
		// We seem to be in sync according to the legacy rules. In the merge
		// world, it can also mean we're stuck on the merge block, waiting for
		// a beacon client. In the latter case, notify the user.
		if ttd := cs.handler.chain.Config().TerminalTotalDifficulty; ttd != nil && ourTD.Cmp(ttd) >= 0 && time.Since(cs.warned) > 10*time.Second {
			log.Warn("Local chain is post-merge, waiting for beacon client sync switch-over...")
			cs.warned = time.Now()
		}
		return nil // We're in sync
		// } else if op.td.Cmp(new(big.Int).Add(ourTD, new(big.Int).SetUint64(10*2))) > 0 {
		// 	if cs.handler.acceptTxs.Load() && rand.New(rand.NewSource(time.Now().UnixNano())).Int31n(10) < 1 {
		// 		// There is only a 1/10 probability of disabling transaction acceptance.
		// 		// This randomness helps protect against attacks where a malicious node falsely claims to have higher blocks.
		// 		cs.handler.acceptTxs.Store(false)
		// 		log.Info("Disable transaction acceptance randomly for the delay exceeding 10 blocks.")
		// 	}
	} else if op.td.Cmp(new(big.Int).Add(ourTD, common.Big2)) <= 0 { // common.Big2: difficulty of an in-turn block
		// On BSC, blocks are produced much faster than on Ethereum.
		// If the node is only slightly behind (e.g., 1 block), syncing is unnecessary.
		// It's likely still processing broadcasted blocks(such as including a big tx) or block hash announcements.
		// In most cases, the node will catch up within 2 seconds.
		time.Sleep(2 * time.Second)

		// Re-check local head to see if it has caught up
		if _, latestTD := cs.modeAndLocalHead(); ourTD.Cmp(latestTD) < 0 {
			log.Trace("The local head is already caught up; synchronization is not required.")
			return nil
		}
	}

	ids := cs.round.batch(peers, peer.ID())
	if len(ids) == 0 && cs.forced {
		cs.round = syncRound{}
		ids = cs.round.batch(peers, peer.ID())
	}
	batch := make([]*chainSyncOp, 0, len(ids))
	for _, id := range ids {
		batch = append(batch, peerToSyncOp(mode, peers[id]))
	}
	return batch
}

func peerToSyncOp(mode downloader.SyncMode, p *eth.Peer) *chainSyncOp {
	peerHead, peerTD := p.Head()
	return &chainSyncOp{mode: mode, peer: p, td: peerTD, head: peerHead}
}

func (cs *chainSyncer) modeAndLocalHead() (downloader.SyncMode, *big.Int) {
	// If we're in snap sync mode, return that directly
	if cs.handler.snapSync.Load() {
		block := cs.handler.chain.CurrentSnapBlock()
		td := cs.handler.chain.GetTd(block.Hash(), block.Number.Uint64())
		return ethconfig.SnapSync, td
	}
	// We are probably in full sync, but we might have rewound to before the
	// snap sync pivot, check if we should re-enable snap sync.
	head := cs.handler.chain.CurrentBlock()
	if pivot := rawdb.ReadLastPivotNumber(cs.handler.database); pivot != nil {
		if head.Number.Uint64() < *pivot {
			block := cs.handler.chain.CurrentSnapBlock()
			td := cs.handler.chain.GetTd(block.Hash(), block.Number.Uint64())
			return ethconfig.SnapSync, td
		}
	}
	// We are in a full sync, but the associated head state is missing. To complete
	// the head state, forcefully rerun the snap sync. Note it doesn't mean the
	// persistent state is corrupted, just mismatch with the head block.
	if !cs.handler.chain.NoTries() && !cs.handler.chain.HasState(head.Root) {
		block := cs.handler.chain.CurrentSnapBlock()
		td := cs.handler.chain.GetTd(block.Hash(), block.Number.Uint64())
		log.Info("Reenabled snap sync as chain is stateless")
		return ethconfig.SnapSync, td
	}
	// Nope, we're really full syncing
	td := cs.handler.chain.GetTd(head.Hash(), head.Number.Uint64())
	return ethconfig.FullSync, td
}

// startSync races only the head probes. There is still one active downloader.
func (cs *chainSyncer) startSync(batch []*chainSyncOp) {
	done := make(chan []string, 1)
	cs.doneCh = done
	go func() {
		failed, _ := cs.handler.syncBatch(batch)
		done <- failed
	}()
}

func (h *handler) syncBatch(batch []*chainSyncOp) ([]string, error) {
	type result struct {
		op   *chainSyncOp
		head *downloader.SyncHead
		err  error
	}
	cancel := make(chan struct{})
	results := make(chan result, len(batch))
	// Cover dispatch and cleanup time as well as waiting for the response.
	timer := time.NewTimer(h.downloader.HeadProbeTimeout())
	defer timer.Stop()
	for _, op := range batch {
		go func() {
			log.Debug("Probing sync head", "peer", op.peer.ID(), "head", op.head, "batchSize", len(batch))
			head, err := h.downloader.ProbeSyncHead(op.peer.ID(), op.head, op.mode, cancel)
			results <- result{op, head, err}
		}()
	}
	var failed []string
	for range batch {
		select {
		case <-timer.C:
			close(cancel)
			failed = failed[:0]
			for _, op := range batch {
				failed = append(failed, op.peer.ID())
			}
			return failed, errors.New("sync head probes timed out")
		case <-h.quitSync:
			close(cancel)
			return failed, errors.New("sync stopped")
		case r := <-results:
			if r.err != nil {
				failed = append(failed, r.op.peer.ID())
				continue
			}
			close(cancel)
			if err := h.doSync(r.op, r.head); err != nil {
				return append(failed, r.op.peer.ID()), err
			}
			return nil, nil
		}
	}
	close(cancel)
	return failed, errors.New("no usable remote head in batch")
}

// doSync continues with the candidate that supplied the checked head.
func (h *handler) doSync(op *chainSyncOp, headResponse *downloader.SyncHead) error {
	syncStart := time.Now()
	previous := h.chain.CurrentBlock().Hash()
	log.Info("[DL-ATTACK-EXP] sync_start", "peer", op.peer.ID(), "mode", op.mode, "head", op.head, "td", op.td, "synced", h.acceptTxs.Load())
	// Run the sync cycle, and disable snap sync if we're past the pivot block
	err := h.downloader.SyncFromHead(headResponse, op.peer.Name(), op.td, h.chain.Config().TerminalTotalDifficulty)
	if err == nil && h.chain.CurrentBlock().Hash() == previous && h.chain.GetBlockByHash(op.head) == nil {
		err = errors.New("sync ended without advancing the chain")
	}
	log.Info("[DL-ATTACK-EXP] sync_end", "peer", op.peer.ID(), "elapsed", time.Since(syncStart), "err", err, "synced", h.acceptTxs.Load())
	if err != nil {
		return err
	}
	h.enableSyncedFeatures()

	head := h.chain.CurrentBlock()
	if head.Number.Uint64() > 0 {
		// We've completed a sync cycle, notify all peers of new state. This path is
		// essential in star-topology networks where a gateway node needs to notify
		// all its out-of-date peers of the availability of a new block. This failure
		// scenario will most often crop up in private and hackathon networks with
		// degenerate connectivity, but it should be healthy for the mainnet too to
		// more reliably update peers or the local TD state.
		if block := h.chain.GetBlock(head.Hash(), head.Number.Uint64()); block != nil {
			if head.Number.Uint64() == 1 { // Update TD from all receivers during network initialization.
				h.BroadcastBlock(block, true)
			} else {
				h.BroadcastBlock(block, false)
			}
		}
	}
	return nil
}
