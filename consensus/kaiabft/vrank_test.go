// Copyright 2026 The Kaia Authors
// This file is part of the Kaia library.
//
// The Kaia library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The Kaia library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the Kaia library. If not, see <http://www.gnu.org/licenses/>.

package kaiabft

import (
	"math/big"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus/bft"
	"github.com/kaiachain/kaia/crypto"
	vrank_mock "github.com/kaiachain/kaia/kaiax/vrank/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// relayedPreprepare is one call the VRank module received from the relay.
type relayedPreprepare struct {
	block *types.Block
	view  *bft.View
}

// recordVRank registers a VRank module that records every relayed PRE-PREPARE.
func recordVRank(t *testing.T, b *backend) <-chan relayedPreprepare {
	got := make(chan relayedPreprepare, 4)
	mVRank := vrank_mock.NewMockVRankModule(gomock.NewController(t))
	mVRank.EXPECT().HandleIstanbulPreprepare(gomock.Any(), gomock.Any()).Do(func(block *types.Block, view *bft.View) {
		got <- relayedPreprepare{block, view}
	}).AnyTimes()
	b.RegisterVRankModule(mVRank)
	return got
}

// requireRelayed checks that the next relayed PRE-PREPARE is block at (sequence, round).
func requireRelayed(t *testing.T, got <-chan relayedPreprepare, block *types.Block, sequence, round int64) {
	t.Helper()
	select {
	case r := <-got:
		require.NotNil(t, r.block)
		assert.Equal(t, block.Hash(), r.block.Hash())
		assert.Equal(t, sequence, r.view.Sequence.Int64())
		assert.Equal(t, round, r.view.Round.Int64())
	case <-time.After(2 * time.Second):
		t.Fatalf("no VRank relay for round %d", round)
	}
}

// requireNoMoreRelayed checks, once the relay has stopped and so delivered
// everything it took, that nothing else reached the VRank module.
func requireNoMoreRelayed(t *testing.T, got <-chan relayedPreprepare) {
	t.Helper()
	select {
	case r := <-got:
		t.Fatalf("unexpected VRank relay for round %d", r.view.Round.Int64())
	default:
	}
}

// A validator that accepts the proposer's PRE-PREPARE relays it to VRank.
func TestAcceptedPreprepareReachesVRank(t *testing.T) {
	parent := newEmptyBlock(9, common.Hash{})
	chain := &fakeChain{cfg: legacyConfig(), current: parent, headers: map[common.Hash]*types.Header{parent.Hash(): parent.Header()}}
	b, key := newTestBackend(t, chain)
	self := crypto.PubkeyToAddress(key.PublicKey)
	proposerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	proposer := crypto.PubkeyToAddress(proposerKey.PublicKey)

	got := recordVRank(t, b)
	b.startPrepreparedRelay()

	block := newEmptyBlock(10, parent.Hash())
	m := newTestMachine(b, 10, 0, nil, []common.Address{self, proposer})
	m.state = stateAcceptRequest
	m.proposer = proposer
	pp := &bft.Preprepare{View: &bft.View{Sequence: big.NewInt(10), Round: big.NewInt(0)}, Proposal: block}
	require.NoError(t, m.handlePreprepare(&wireMessage{Code: bft.MsgPreprepare, Msg: mustEncode(t, pp)}, proposer))

	requireRelayed(t, got, block, 10, 0)
	b.stopPrepreparedRelay()
	requireNoMoreRelayed(t, got)
}

// The proposer verifies and accepts its own PRE-PREPARE when it comes back
// through the event loop, like the proposal of a peer, and relays it to VRank.
func TestProposerSelfAcceptReachesVRank(t *testing.T) {
	parent := newEmptyBlock(9, common.Hash{})
	chain := &fakeChain{cfg: legacyConfig(), current: parent, headers: map[common.Hash]*types.Header{parent.Hash(): parent.Header()}}
	b, key := newTestBackend(t, chain)
	self := crypto.PubkeyToAddress(key.PublicKey)
	otherKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	other := crypto.PubkeyToAddress(otherKey.PublicKey)

	got := recordVRank(t, b)
	b.startPrepreparedRelay()
	msgs, stop := captureMessages(b)
	defer stop()

	m := newTestMachine(b, 10, 1, nil, []common.Address{self, other})
	m.state = stateAcceptRequest
	m.proposer = self
	block := newIstanbulBlock(t, b, 10, parent.Hash())
	m.sendPreprepare(&bft.Request{Proposal: block})
	require.Equal(t, stateAcceptRequest, m.state, "a sent proposal is not accepted yet")

	msg := recvMessage(t, b, msgs)
	require.NoError(t, m.handlePreprepare(msg, self))
	require.Equal(t, statePreprepared, m.state)

	requireRelayed(t, got, block, 10, 1)
	b.stopPrepreparedRelay()
	requireNoMoreRelayed(t, got)
}

// The relay runs exactly while the engine is started: an accepted PRE-PREPARE
// reaches VRank once per run, and none does while the engine is stopped.
func TestVRankRelayFollowsLifecycle(t *testing.T) {
	genesis := newEmptyBlock(0, common.Hash{})
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig(), current: genesis})
	got := recordVRank(t, b)
	accept := func(round int64) *types.Block {
		block := newEmptyBlock(1, genesis.Hash())
		b.eventMux.Post(prepreparedEvent{Block: block, View: &bft.View{Sequence: big.NewInt(1), Round: big.NewInt(round)}})
		return block
	}

	require.NoError(t, b.Start(b.chain, nil))
	requireRelayed(t, got, accept(0), 1, 0)
	require.NoError(t, b.Stop())

	accept(1)

	require.NoError(t, b.Start(b.chain, nil))
	requireRelayed(t, got, accept(2), 1, 2)
	require.NoError(t, b.Stop())
	requireNoMoreRelayed(t, got)
}
