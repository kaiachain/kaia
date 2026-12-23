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
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus/bft"
	gov_mock "github.com/kaiachain/kaia/kaiax/gov/mock"
	valset_mock "github.com/kaiachain/kaia/kaiax/valset/mock"
	"github.com/stretchr/testify/require"
)

func preprepareMsg(t *testing.T, seq, round int64, m *machine, proposal bft.Proposal) *wireMessage {
	pp := &bft.Preprepare{View: &bft.View{Sequence: big.NewInt(seq), Round: big.NewInt(round)}, Proposal: proposal}
	return &wireMessage{Code: bft.MsgPreprepare, Msg: mustEncode(t, pp), Address: m.proposer, Hash: proposal.ParentHash()}
}

// A second PRE-PREPARE for a view that already accepted a proposal is ignored,
// even if it is invalid: it must not start a round change.
func TestSecondPreprepareIsIgnored(t *testing.T) {
	accepted := newEmptyBlock(10, common.Hash{1})
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig(), badBlocks: true})
	proposer := common.Address{0xaa}
	m := newTestMachine(b, 10, 0, accepted, []common.Address{b.address, proposer})
	m.proposer = proposer

	err := m.handlePreprepare(preprepareMsg(t, 10, 0, m, newEmptyBlock(10, common.Hash{2})), proposer)
	require.ErrorIs(t, err, errIgnored)
	require.Zero(t, m.round.Sign(), "a duplicate must not start a round change")
	require.Equal(t, accepted.Hash(), m.preprepare.Proposal.Hash())
}

// A ROUND CHANGE is bound to the parent recorded for the height, both when it
// is sent and when it is received.
func TestRoundChangeCarriesParentOfHeight(t *testing.T) {
	parent, moved := newEmptyBlock(9, common.Hash{1}), newEmptyBlock(10, common.Hash{2})
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig(), current: moved})
	peer := common.Address{0xaa}
	valsetModule := valset_mock.NewMockValsetModule(gomock.NewController(t))
	valsetModule.EXPECT().GetProposer(gomock.Any(), gomock.Any()).Return(peer, nil).AnyTimes()
	b.valsetModule = valsetModule
	m := newTestMachine(b, 10, 0, nil, []common.Address{b.address, peer})
	m.parentHash = parent.Hash()

	vote := subjectMsg(t, bft.MsgRoundChange, peer, 10, 1)
	require.ErrorIs(t, m.handleRoundChange(vote, peer), errInconsistentSubject)
	require.Nil(t, m.maxRoundChangeRound(1), "a vote on another parent must not be retained")

	msgs, unsubscribe := captureMessages(b)
	defer unsubscribe()
	m.sendRoundChange(common.Big1)
	sent := recvMessage(t, b, msgs)
	require.Equal(t, parent.Hash(), sent.Hash, "the live head must not replace the recorded parent")
}

func TestSendPreprepareRespectsLock(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	locked, own := newIstanbulBlock(t, b, 10, common.Hash{1}), newIstanbulBlock(t, b, 10, common.Hash{2})
	m := newTestMachine(b, 10, 1, locked, []common.Address{b.address})
	m.proposer = b.address
	m.lockHash()
	msgs, unsubscribe := captureMessages(b)
	defer unsubscribe()

	m.sendPreprepare(&bft.Request{Proposal: own})
	expectNoMessage(t, msgs)

	m.sendPreprepare(&bft.Request{Proposal: m.preprepare.Proposal})
	var pp *bft.Preprepare
	require.NoError(t, recvMessage(t, b, msgs).Decode(&pp))
	require.Equal(t, m.lockedHash, pp.Proposal.Hash())
}

// A block built for a later height does not replace the pending request of the
// current height, which a later round of this height may still propose.
func TestFutureRequestKeepsPendingRequest(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig(), current: newEmptyBlock(9, common.Hash{1})})
	m := newTestMachine(b, 10, 0, nil, []common.Address{b.address})
	current := newIstanbulBlock(t, b, 10, common.Hash{1})
	require.NoError(t, m.handleRequest(&bft.Request{Proposal: current}))

	stop := runMachine(m)
	b.eventMux.Post(requestEvent{Proposal: newIstanbulBlock(t, b, 11, common.Hash{2})})
	stop()
	require.Equal(t, current.Hash(), m.pendingRequest.Proposal.Hash())
}

// The proposer of a new round proposes its pending request.
func TestNewRoundProposesPendingRequest(t *testing.T) {
	parent := newEmptyBlock(0, common.Hash{})
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig(), current: parent})
	validators := []common.Address{b.address}
	valsetModule := valset_mock.NewMockValsetModule(gomock.NewController(t))
	valsetModule.EXPECT().GetCouncil(uint64(1)).Return(validators, nil)
	valsetModule.EXPECT().GetDemotedValidators(uint64(1)).Return(nil, nil)
	valsetModule.EXPECT().GetCommittee(uint64(1), uint64(1)).Return(validators, nil)
	valsetModule.EXPECT().GetProposer(uint64(1), uint64(1)).Return(b.address, nil)
	b.RegisterKaiaxModules(gov_mock.NewMockGovModule(gomock.NewController(t)), valsetModule)
	m := newTestMachine(b, 1, 0, nil, validators)
	m.pendingRequest = &bft.Request{Proposal: newIstanbulBlock(t, b, 1, parent.Hash())}
	requests := b.eventMux.Subscribe(requestEvent{})
	defer requests.Unsubscribe()
	msgs, unsubscribe := captureMessages(b)
	defer unsubscribe()

	m.startNewRound(common.Big1)
	defer m.stopTimer()
	require.EqualValues(t, bft.MsgPreprepare, recvMessage(t, b, msgs).Code)
	expectNoMessage(t, msgs)
	select {
	case <-requests.Chan():
		t.Fatal("unexpected request event")
	default:
	}
}

// When the round timer fires, the event loop sends a ROUND CHANGE for the next
// round.
func TestRoundTimeoutSendsRoundChange(t *testing.T) {
	parent := newEmptyBlock(0, common.Hash{})
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig(), current: parent})
	b.timeout = 20
	valsetModule := valset_mock.NewMockValsetModule(gomock.NewController(t))
	valsetModule.EXPECT().GetProposer(gomock.Any(), gomock.Any()).Return(common.Address{}, nil).AnyTimes()
	valsetModule.EXPECT().GetCommittee(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes() // no peer to gossip to
	b.valsetModule = valsetModule
	m := newTestMachine(b, 1, 0, nil, []common.Address{b.address})
	m.parentHash = parent.Hash()
	sent := b.eventMux.Subscribe(messageEvent{})
	defer sent.Unsubscribe()

	stop := runMachine(m)
	m.newRoundChangeTimer()
	select {
	case ev := <-sent.Chan():
		var msg wireMessage
		require.NoError(t, msg.FromPayloadForFork(ev.Data.(messageEvent).Payload, b.isPermissionlessAt, nil))
		require.Equal(t, uint64(bft.MsgRoundChange), msg.Code)
		var sub bft.Subject
		require.NoError(t, msg.Decode(&sub))
		require.Equal(t, int64(1), sub.View.Round.Int64())
	case <-time.After(3 * time.Second):
		t.Error("no ROUND CHANGE after the round timed out")
	}
	stop()
}

// Four validators decide a block. The quorum is three, and a validator that sent
// both PREPARE and COMMIT counts once. A node that locked the block keeps it
// through a round change, which itself needs a quorum.
func TestQuorumAndLock(t *testing.T) {
	proposer, v1, v2 := common.Address{1}, common.Address{2}, common.Address{3}
	parent := newEmptyBlock(0, common.Hash{})
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig(), current: parent})
	validators := []common.Address{b.address, proposer, v1, v2}
	valsetModule := valset_mock.NewMockValsetModule(gomock.NewController(t))
	valsetModule.EXPECT().GetCouncil(gomock.Any()).Return(validators, nil).AnyTimes()
	valsetModule.EXPECT().GetDemotedValidators(gomock.Any()).Return(nil, nil).AnyTimes()
	valsetModule.EXPECT().GetCommittee(gomock.Any(), gomock.Any()).Return(validators, nil).AnyTimes()
	valsetModule.EXPECT().GetProposer(gomock.Any(), gomock.Any()).Return(proposer, nil).AnyTimes()
	b.RegisterKaiaxModules(gov_mock.NewMockGovModule(gomock.NewController(t)), valsetModule)
	m := newMachine(b)
	m.startNewRound(common.Big0)
	defer m.stopTimer()
	require.Equal(t, 3, m.requiredMessageCount)

	block := newIstanbulBlock(t, b, 1, parent.Hash())
	require.NoError(t, m.handlePreprepare(preprepareMsg(t, 1, 0, m, block), proposer))
	require.Equal(t, statePreprepared, m.state)
	vote := func(src common.Address) *wireMessage {
		return &wireMessage{Code: bft.MsgPrepare, Msg: mustEncode(t, m.subject()), Address: src}
	}

	require.NoError(t, m.handlePrepare(vote(proposer), proposer))
	require.NoError(t, m.handlePrepare(vote(v1), v1))
	m.commits.Add(vote(v1))
	require.NoError(t, m.handlePrepare(vote(v1), v1))
	require.Equal(t, statePreprepared, m.state, "two validators are no quorum")
	require.False(t, m.isHashLocked())
	require.NoError(t, m.handlePrepare(vote(v2), v2))
	require.Equal(t, statePrepared, m.state)
	require.Equal(t, block.Hash(), m.lockedHash)

	roundChange := func(src common.Address) error {
		sub := &bft.Subject{View: &bft.View{Sequence: common.Big1, Round: common.Big1}, PrevHash: parent.Hash()}
		return m.handleRoundChange(&wireMessage{Code: bft.MsgRoundChange, Msg: mustEncode(t, sub), Address: src}, src)
	}
	require.ErrorIs(t, roundChange(proposer), errIgnored)
	require.ErrorIs(t, roundChange(v1), errIgnored)
	require.Zero(t, m.round.Sign(), "two validators are no quorum")
	require.NoError(t, roundChange(v2))
	require.Equal(t, int64(1), m.round.Int64())
	require.Equal(t, stateAcceptRequest, m.state)
	require.Equal(t, block.Hash(), m.lockedHash)
	require.Equal(t, block.Hash(), m.preprepare.Proposal.Hash())
}
