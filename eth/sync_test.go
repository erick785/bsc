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
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/downloader"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/eth/protocols/snap"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"
)

// Tests that snap sync is disabled after a successful sync cycle.
func TestSnapSyncDisabling68(t *testing.T) { testSnapSyncDisabling(t, eth.ETH68, snap.SNAP1) }

// Tests that snap sync gets disabled as soon as a real block is successfully
// imported into the blockchain.
func testSnapSyncDisabling(t *testing.T, ethVer uint, snapVer uint) {
	t.Parallel()

	// Create an empty handler and ensure it's in snap sync mode
	empty := newTestHandler()
	if !empty.handler.snapSync.Load() {
		t.Fatalf("snap sync disabled on pristine blockchain")
	}
	defer empty.close()

	// Create a full handler and ensure snap sync ends up disabled
	full := newTestHandlerWithBlocks(1024)
	if full.handler.snapSync.Load() {
		t.Fatalf("snap sync not disabled on non-empty blockchain")
	}
	defer full.close()

	// Sync up the two handlers via both `eth` and `snap`
	caps := []p2p.Cap{{Name: "eth", Version: ethVer}, {Name: "snap", Version: snapVer}}

	emptyPipeEth, fullPipeEth := p2p.MsgPipe()
	defer emptyPipeEth.Close()
	defer fullPipeEth.Close()

	emptyPeerEth := eth.NewPeer(ethVer, p2p.NewPeer(enode.ID{1}, "", caps), emptyPipeEth, empty.txpool)
	fullPeerEth := eth.NewPeer(ethVer, p2p.NewPeer(enode.ID{2}, "", caps), fullPipeEth, full.txpool)
	defer emptyPeerEth.Close()
	defer fullPeerEth.Close()

	go empty.handler.runEthPeer(emptyPeerEth, func(peer *eth.Peer) error {
		return eth.Handle((*ethHandler)(empty.handler), peer)
	})
	go full.handler.runEthPeer(fullPeerEth, func(peer *eth.Peer) error {
		return eth.Handle((*ethHandler)(full.handler), peer)
	})

	emptyPipeSnap, fullPipeSnap := p2p.MsgPipe()
	defer emptyPipeSnap.Close()
	defer fullPipeSnap.Close()

	emptyPeerSnap := snap.NewPeer(snapVer, p2p.NewPeer(enode.ID{1}, "", caps), emptyPipeSnap)
	fullPeerSnap := snap.NewPeer(snapVer, p2p.NewPeer(enode.ID{2}, "", caps), fullPipeSnap)

	go empty.handler.runSnapExtension(emptyPeerSnap, func(peer *snap.Peer) error {
		return snap.Handle((*snapHandler)(empty.handler), peer)
	})
	go full.handler.runSnapExtension(fullPeerSnap, func(peer *snap.Peer) error {
		return snap.Handle((*snapHandler)(full.handler), peer)
	})
	// Wait a bit for the above handlers to start
	time.Sleep(250 * time.Millisecond)

	// Check that snap sync was disabled
	_, peer := empty.handler.peers.syncPeers()
	op := peerToSyncOp(ethconfig.SnapSync, peer)
	if _, err := empty.handler.syncBatch([]*chainSyncOp{op}); err != nil {
		t.Fatal("sync failed:", err)
	}
	// Downloader internally has to wait for a timer (3s) to be expired before
	// exiting. Poll after to determine if sync is disabled.
	time.Sleep(time.Second * 3)
	for timeout := time.After(time.Second); ; {
		select {
		case <-timeout:
			t.Fatalf("snap sync not disabled after successful synchronisation")
		case <-time.After(100 * time.Millisecond):
			if !empty.handler.snapSync.Load() {
				return
			}
		}
	}
}

func TestFullSyncWithBlobs(t *testing.T) {
	testChainSyncWithBlobs(t, ethconfig.FullSync, 128, 128, false)
}

func TestSnapSyncWithBlobs(t *testing.T) {
	testChainSyncWithBlobs(t, ethconfig.SnapSync, 128, 128, false)
}

func TestFullSyncWithUnresponsiveFirstSource(t *testing.T) {
	testChainSyncWithBlobs(t, ethconfig.FullSync, 16, 16, true)
}

func testChainSyncWithBlobs(t *testing.T, mode downloader.SyncMode, preCancunBlks, postCancunBlks uint64, unresponsiveFirst bool) {
	t.Parallel()
	config := *params.ParliaTestChainConfig
	cancunTime := (preCancunBlks + 1) * 10
	config.CancunTime = &cancunTime

	// Create an empty handler
	empty := newTestParliaHandlerAfterCancun(t, &config, mode, 0, 0)
	defer empty.close()
	if ethconfig.SnapSync == mode && !empty.handler.snapSync.Load() {
		t.Fatalf("snap sync disabled on pristine blockchain")
	}

	// Create a full handler
	full := newTestParliaHandlerAfterCancun(t, &config, mode, preCancunBlks, postCancunBlks)
	defer full.close()
	if ethconfig.SnapSync == mode && full.handler.snapSync.Load() {
		t.Fatalf("snap sync not disabled on non-empty blockchain")
	}

	// check blocks and blobs
	checkChainWithBlobs(t, full.chain, preCancunBlks, postCancunBlks)

	// Sync up the two handlers via both `eth` and `snap`
	ethVer := uint(eth.ETH68)
	snapVer := uint(snap.SNAP1)

	// Sync up the two handlers via both `eth` and `snap`
	caps := []p2p.Cap{{Name: "eth", Version: ethVer}, {Name: "snap", Version: snapVer}}

	emptyPipeEth, fullPipeEth := p2p.MsgPipe(true)
	defer emptyPipeEth.Close()
	defer fullPipeEth.Close()

	emptyPeerEth := eth.NewPeer(ethVer, p2p.NewPeer(enode.ID{1}, "", caps), emptyPipeEth, empty.txpool)
	fullPeerEth := eth.NewPeer(ethVer, p2p.NewPeer(enode.ID{2}, "", caps), fullPipeEth, full.txpool)
	defer emptyPeerEth.Close()
	defer fullPeerEth.Close()

	go empty.handler.runEthPeer(emptyPeerEth, func(peer *eth.Peer) error {
		return eth.Handle((*ethHandler)(empty.handler), peer)
	})
	go full.handler.runEthPeer(fullPeerEth, func(peer *eth.Peer) error {
		return eth.Handle((*ethHandler)(full.handler), peer)
	})

	emptyPipeSnap, fullPipeSnap := p2p.MsgPipe(true)
	defer emptyPipeSnap.Close()
	defer fullPipeSnap.Close()

	emptyPeerSnap := snap.NewPeer(snapVer, p2p.NewPeer(enode.ID{1}, "", caps), emptyPipeSnap)
	fullPeerSnap := snap.NewPeer(snapVer, p2p.NewPeer(enode.ID{2}, "", caps), fullPipeSnap)

	go empty.handler.runSnapExtension(emptyPeerSnap, func(peer *snap.Peer) error {
		return snap.Handle((*snapHandler)(empty.handler), peer)
	})
	go full.handler.runSnapExtension(fullPeerSnap, func(peer *snap.Peer) error {
		return snap.Handle((*snapHandler)(full.handler), peer)
	})

	for empty.handler.peers.snapLen() < 1 {
		// Wait a bit for the above handlers to start
		time.Sleep(100 * time.Millisecond)
	}

	_, peer := empty.handler.peers.syncPeers()
	op := peerToSyncOp(mode, peer)
	batch := []*chainSyncOp{op}
	var started chan struct{}
	if unresponsiveFirst {
		// Only the head probe is unavailable. All block data goes through the
		// existing in-process protocol pipe to the populated reference chain.
		near, far := p2p.MsgPipe(true)
		first := eth.NewPeer(ethVer, p2p.NewPeer(enode.ID{3}, "", caps), near, empty.txpool)
		source := eth.NewPeer(ethVer, p2p.NewPeer(enode.ID{4}, "", caps), far, full.txpool)
		defer first.Close()
		defer source.Close()
		defer near.Close()
		go eth.Handle((*ethHandler)(empty.handler), first)
		go eth.Handle((*ethHandler)(full.handler), source)
		started = make(chan struct{})
		fixture := &syncProbeFixture{Peer: first, started: started}
		dl := empty.handler.downloader
		require.NoError(t, dl.RegisterPeer(first.ID(), ethVer, fixture))
		defer dl.UnregisterPeer(first.ID())
		batch = []*chainSyncOp{{mode: mode, peer: first, head: op.head, td: op.td}, op}
		require.Zero(t, empty.chain.CurrentBlock().Number.Uint64())
	}
	timeout := empty.handler.downloader.HeadProbeTimeout()
	begin := time.Now()
	_, err := empty.handler.syncBatch(batch)
	require.NoError(t, err)
	if unresponsiveFirst {
		select {
		case <-started:
		default:
			t.Fatal("first source was never probed")
		}
		require.Less(t, time.Since(begin), timeout)
		require.Equal(t, full.chain.CurrentBlock().Hash(), empty.chain.CurrentBlock().Hash())
	}
	// Check that snap sync was disabled
	if !empty.handler.synced.Load() {
		t.Fatalf("full sync not done after successful synchronisation")
	}

	// check blocks and blobs
	checkChainWithBlobs(t, empty.chain, preCancunBlks, postCancunBlks)
}

func checkChainWithBlobs(t *testing.T, chain *core.BlockChain, preCancunBlks, postCancunBlks uint64) {
	block := chain.GetBlockByNumber(preCancunBlks)
	require.NotNil(t, block, preCancunBlks)
	require.Nil(t, chain.GetSidecarsByHash(block.Hash()), preCancunBlks)
	block = chain.GetBlockByNumber(preCancunBlks + 1)
	require.NotNil(t, block, preCancunBlks+1)
	require.NotNil(t, chain.GetSidecarsByHash(block.Hash()), preCancunBlks+1)
	block = chain.GetBlockByNumber(preCancunBlks + postCancunBlks)
	require.NotNil(t, block, preCancunBlks+postCancunBlks)
	require.NotNil(t, chain.GetSidecarsByHash(block.Hash()), preCancunBlks+postCancunBlks)
}

func TestSyncRoundPreservesOrder(t *testing.T) {
	connected := map[string]*eth.Peer{"a": nil, "b": nil, "c": nil, "d": nil, "e": nil}
	var round syncRound
	first := round.batch(connected, "a")
	require.Len(t, first, 2)
	require.Equal(t, "a", first[0])
	require.NotEqual(t, first[0], first[1])
	left := slices.DeleteFunc(slices.Clone(round.pending), func(id string) bool { return slices.Contains(first, id) })
	for _, id := range first {
		round.failed[id] = true
	}
	delete(connected, first[1])
	connected["new"] = nil
	require.Equal(t, left[0], round.batch(connected, "new")[0])
	require.Equal(t, append(left, "new"), round.pending)
	connected[first[1]] = nil // A failed peer reconnects with the same ID.
	for len(round.pending) > 0 {
		batch := round.batch(connected, first[1])
		for _, id := range batch {
			require.False(t, round.failed[id])
			round.failed[id] = true
		}
	}
	require.Len(t, round.failed, len(connected))
}

// Local transport fixture. The second request observes a ready head, then an
// ordinary transport failure during ancestor lookup.
type syncProbeFixture struct {
	*eth.Peer
	head    *types.Header
	started chan struct{}
	waitFor <-chan struct{}
	readErr error
}

func (p *syncProbeFixture) RequestHeadersByHash(hash common.Hash, amount, skip int, reverse bool, sink chan *eth.Response) (*eth.Request, error) {
	req := &eth.Request{}
	if p.head == nil {
		close(p.started)
		return req, nil
	}
	<-p.waitFor
	headers := eth.BlockHeadersRequest{p.head}
	go func() {
		sink <- &eth.Response{Req: req, Res: &headers, Meta: []common.Hash{p.head.Hash()}, Done: make(chan error, 1)}
	}()
	return req, nil
}

func (p *syncProbeFixture) RequestHeadersByNumber(uint64, int, int, bool, chan *eth.Response) (*eth.Request, error) {
	return nil, p.readErr
}

func TestSyncBatchKeepsCanceledPeerAfterDownloadFailure(t *testing.T) {
	local := newTestHandler()
	defer local.close()
	started := make(chan struct{})
	header := &types.Header{Number: big.NewInt(1), Difficulty: big.NewInt(2)}
	transportErr := errors.New("fixture connection closed")
	var batch []*chainSyncOp
	for i := byte(1); i <= 2; i++ {
		p := eth.NewPeer(eth.ETH68, p2p.NewPeer(enode.ID{i}, "", nil), nil, local.txpool)
		defer p.Close()
		fixture := &syncProbeFixture{Peer: p, started: started}
		if i == 2 {
			fixture.head, fixture.waitFor, fixture.readErr = header, started, transportErr
		}
		require.NoError(t, local.handler.downloader.RegisterPeer(p.ID(), eth.ETH68, fixture))
		batch = append(batch, &chainSyncOp{mode: downloader.FullSync, peer: p, head: header.Hash(), td: big.NewInt(3)})
	}
	begin := time.Now()
	failed, err := local.handler.syncBatch(batch)
	require.ErrorIs(t, err, transportErr)
	require.Less(t, time.Since(begin), local.handler.downloader.HeadProbeTimeout())
	require.Equal(t, []string{batch[1].peer.ID()}, failed)
	peers := map[string]*eth.Peer{batch[0].peer.ID(): batch[0].peer, batch[1].peer.ID(): batch[1].peer}
	var round syncRound
	round.batch(peers, batch[0].peer.ID())
	round.failed[failed[0]] = true
	require.Equal(t, []string{batch[0].peer.ID()}, round.batch(peers, batch[1].peer.ID()))
}
