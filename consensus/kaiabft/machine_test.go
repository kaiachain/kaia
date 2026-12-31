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
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus"
	"github.com/kaiachain/kaia/consensus/bft"
	"github.com/kaiachain/kaia/consensus/istanbul"
	gov_mock "github.com/kaiachain/kaia/kaiax/gov/mock"
	"github.com/kaiachain/kaia/kaiax/valset"
	valset_mock "github.com/kaiachain/kaia/kaiax/valset/mock"
	"github.com/stretchr/testify/assert"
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

// A proposer signs one proposal in a view, also when a second block of its worker
// arrives before the first proposal has come back to it.
func TestOneProposalPerView(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig(), current: newEmptyBlock(9, common.Hash{1})})
	m := newTestMachine(b, 10, 0, nil, []common.Address{b.address})
	m.state, m.proposer = stateAcceptRequest, b.address
	msgs, unsubscribe := captureMessages(b)
	defer unsubscribe()

	first, second := newIstanbulBlock(t, b, 10, common.Hash{1}), newIstanbulBlock(t, b, 10, common.Hash{2})
	require.NoError(t, m.handleRequest(&bft.Request{Proposal: first}))
	require.NoError(t, m.handleRequest(&bft.Request{Proposal: second}))
	var pp *bft.Preprepare
	require.NoError(t, recvMessage(t, b, msgs).Decode(&pp))
	require.Equal(t, first.Hash(), pp.Proposal.Hash())
	expectNoMessage(t, msgs)

	m.round = common.Big1
	require.NoError(t, m.handleRequest(&bft.Request{Proposal: second}))
	require.NoError(t, recvMessage(t, b, msgs).Decode(&pp))
	require.Equal(t, second.Hash(), pp.Proposal.Hash())
}

// A node that waits for a round change has left its round, so a block that arrives
// then is kept for the next round but not proposed.
func TestRequestWhileWaitingForRoundChange(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig(), current: newEmptyBlock(9, common.Hash{1})})
	m := newTestMachine(b, 10, 1, nil, []common.Address{b.address})
	m.state, m.proposer, m.waitingForRoundChange = stateAcceptRequest, b.address, true
	msgs, unsubscribe := captureMessages(b)
	defer unsubscribe()

	block := newIstanbulBlock(t, b, 10, common.Hash{1})
	require.NoError(t, m.handleRequest(&bft.Request{Proposal: block}))
	expectNoMessage(t, msgs)
	require.Equal(t, block.Hash(), m.pendingRequest.Proposal.Hash())
}

// A block built for another height does not replace the pending request of the
// current height, which a later round of this height may still propose.
func TestRequestForAnotherHeight(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig(), current: newEmptyBlock(9, common.Hash{1})})
	m := newTestMachine(b, 10, 0, nil, []common.Address{b.address})
	current := newIstanbulBlock(t, b, 10, common.Hash{1})
	require.NoError(t, m.handleRequest(&bft.Request{Proposal: current}))

	stop := runMachine(m)
	b.eventMux.Post(requestEvent{Proposal: newIstanbulBlock(t, b, 9, common.Hash{2})})
	b.eventMux.Post(requestEvent{Proposal: newIstanbulBlock(t, b, 11, common.Hash{2})})
	stop()
	require.Equal(t, current.Hash(), m.pendingRequest.Proposal.Hash())
}

// A block that an earlier run built can be posted after the next Start.
func TestRequestOfEarlierRun(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig(), current: newEmptyBlock(9, common.Hash{1})})
	b.run = &run{}
	m := newTestMachine(b, 10, 0, nil, []common.Address{b.address})
	stop := runMachine(m)
	block := newIstanbulBlock(t, b, 10, common.Hash{1})
	b.eventMux.Post(requestEvent{run: b.run, Proposal: block})
	b.eventMux.Post(requestEvent{run: &run{executor: &gatedExecutor{}}, Proposal: newIstanbulBlock(t, b, 10, common.Hash{2})})
	stop()
	require.Equal(t, block.Hash(), m.pendingRequest.Proposal.Hash())
}

// The proposer of a new round proposes its pending request. If it has none, or one
// that turned out to be bad, it asks the worker for a block.
func TestNewRoundProposesPendingRequest(t *testing.T) {
	parent := newEmptyBlock(0, common.Hash{})
	for _, tc := range []struct {
		name         string
		pending, bad bool
	}{
		{"pending request", true, false},
		{"no request", false, false},
		{"bad request", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig(), current: parent, badBlocks: tc.bad})
			validators := []common.Address{b.address}
			valsetModule := valset_mock.NewMockValsetModule(gomock.NewController(t))
			valsetModule.EXPECT().GetCouncil(uint64(1)).Return(validators, nil)
			valsetModule.EXPECT().GetDemotedValidators(uint64(1)).Return(nil, nil)
			valsetModule.EXPECT().GetCommittee(uint64(1), uint64(1)).Return(validators, nil)
			valsetModule.EXPECT().GetProposer(uint64(1), uint64(1)).Return(b.address, nil)
			b.RegisterKaiaxModules(gov_mock.NewMockGovModule(gomock.NewController(t)), valsetModule)
			m := newTestMachine(b, 1, 0, nil, validators)
			if tc.pending {
				m.pendingRequest = &bft.Request{Proposal: newIstanbulBlock(t, b, 1, parent.Hash())}
			}
			builds := make(chan struct{}, 1)
			newSequence := b.SubscribeNewSequence()
			defer newSequence.Unsubscribe()
			go func() {
				for ev := range newSequence.Chan() {
					assert.True(t, ev.Data.(consensus.NewSequenceEvent).IsProposer)
					builds <- struct{}{}
				}
			}()
			msgs, unsubscribe := captureMessages(b)
			defer unsubscribe()

			m.startNewRound(common.Big1)
			defer m.stopTimer()
			if tc.pending && !tc.bad {
				require.EqualValues(t, bft.MsgPreprepare, recvMessage(t, b, msgs).Code)
				require.Empty(t, builds)
			} else {
				select {
				case <-builds:
				case <-time.After(3 * time.Second):
					t.Fatal("no request for a block")
				}
			}
			expectNoMessage(t, msgs)
		})
	}
}

// The first round starts with the next chain head if the committee could not be read
// before. A chain head that was missed is found by the round timer.
func TestMissedRoundStart(t *testing.T) {
	chain := &fakeChain{cfg: legacyConfig(), current: newEmptyBlock(0, common.Hash{})}
	b, _ := newTestBackend(t, chain)
	validators := []common.Address{b.address}
	valsetModule := valset_mock.NewMockValsetModule(gomock.NewController(t))
	valsetModule.EXPECT().GetCouncil(gomock.Any()).Return(nil, errNoModule)
	valsetModule.EXPECT().GetCouncil(gomock.Any()).Return(validators, nil).AnyTimes()
	valsetModule.EXPECT().GetDemotedValidators(gomock.Any()).Return(nil, nil).AnyTimes()
	valsetModule.EXPECT().GetCommittee(gomock.Any(), gomock.Any()).Return(validators, nil).AnyTimes()
	valsetModule.EXPECT().GetProposer(gomock.Any(), gomock.Any()).Return(b.address, nil).AnyTimes()
	b.RegisterKaiaxModules(gov_mock.NewMockGovModule(gomock.NewController(t)), valsetModule)
	m := newMachine(b)
	defer func() { m.stopTimer() }()

	m.startNewRound(common.Big0)
	require.Nil(t, m.sequence)
	require.ErrorIs(t, m.handleRequest(&bft.Request{Proposal: newEmptyBlock(1, common.Hash{})}), errFutureMessage)
	m.handleChainHead()
	require.Equal(t, int64(1), m.sequence.Int64())
	waiting := b.initSealState(&build{}, newIstanbulBlock(t, b, 1, common.Hash{}))

	chain.current = newIstanbulBlock(t, b, 1, common.Hash{})
	m.handleTimeout(&bft.View{Sequence: common.Big1, Round: common.Big1})
	require.Equal(t, int64(2), m.sequence.Int64())
	require.Zero(t, m.round.Sign())
	requireReleased(t, waiting)
}

// A late message or timeout is ignored while the first round could not start.
func TestEventsBeforeFirstRound(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig(), current: newEmptyBlock(0, common.Hash{})})
	valsetModule := valset_mock.NewMockValsetModule(gomock.NewController(t))
	valsetModule.EXPECT().GetCouncil(gomock.Any()).Return(nil, errNoModule).AnyTimes()
	b.RegisterKaiaxModules(gov_mock.NewMockGovModule(gomock.NewController(t)), valsetModule)
	m := newMachine(b)
	m.start()
	require.NoError(t, b.eventMux.Post(backlogEvent{src: b.address, msg: subjectMsg(t, bft.MsgPrepare, b.address, 1, 0)}))
	require.NoError(t, b.eventMux.Post(timeoutEvent{&bft.View{Sequence: common.Big1, Round: common.Big1}}))
	m.stop()
	require.Nil(t, m.sequence)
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

	m.newRoundChangeTimer()
	stop := runMachine(m)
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
	useValidators(t, b, proposer, b.address, proposer, v1, v2)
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

// Only the proposer proposes, only members of the committee vote, and only a
// consensus node asks for a round change.
func TestWhoSendsWhat(t *testing.T) {
	member := common.Address{0xaa}
	for _, tc := range []struct {
		name      string
		send      func(m *machine)
		committee []common.Address
		nodeType  common.ConnType
	}{
		{"PRE-PREPARE of another node", func(m *machine) { m.sendPreprepare(&bft.Request{Proposal: m.preprepare.Proposal}) }, nil, common.CONSENSUSNODE},
		{"PREPARE from outside the committee", (*machine).sendPrepare, []common.Address{member}, common.CONSENSUSNODE},
		{"COMMIT from outside the committee", (*machine).sendCommit, []common.Address{member}, common.CONSENSUSNODE},
		{"ROUND CHANGE of an endpoint node", func(m *machine) { m.sendNextRoundChange("test") }, nil, common.ENDPOINTNODE},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig(), current: newEmptyBlock(9, common.Hash{1})})
			b.nodetype = tc.nodeType
			m := newTestMachine(b, 10, 0, newIstanbulBlock(t, b, 10, common.Hash{1}), []common.Address{b.address, member})
			m.proposer = member
			if tc.committee != nil {
				m.committee = valset.NewAddressSet(tc.committee)
			}
			msgs, unsubscribe := captureMessages(b)
			defer unsubscribe()
			tc.send(m)
			expectNoMessage(t, msgs)
		})
	}
}

// A node that waits for a round change joins a later round as soon as f+1 members
// ask for it, because at least one of them is honest. A node that does not wait
// joins it when its round times out.
func TestJoinLaterRound(t *testing.T) {
	members := []common.Address{{0xaa}, {0xbb}, {0xcc}, {0xdd}}
	for _, waiting := range []bool{true, false} {
		t.Run(fmt.Sprintf("waiting=%v", waiting), func(t *testing.T) {
			chain := &fakeChain{cfg: legacyConfig()}
			b, _ := newTestBackend(t, chain)
			chain.current = newIstanbulBlock(t, b, 9, common.Hash{1})
			useValidators(t, b, members[0], append(members, b.address)...)
			m := newTestMachine(b, 10, 1, nil, append(members, b.address))
			defer m.stopTimer()
			m.waitingForRoundChange, m.f = waiting, 1
			msgs, unsubscribe := captureMessages(b)
			defer unsubscribe()
			round := func() int64 {
				var sub bft.Subject
				msg := recvMessage(t, b, msgs)
				require.Equal(t, uint64(bft.MsgRoundChange), msg.Code)
				require.NoError(t, msg.Decode(&sub))
				return sub.View.Round.Int64()
			}

			for i, member := range members[:2] {
				require.Equal(t, int64(1), m.round.Int64(), "joined after %d members", i)
				m.handleRoundChange(subjectMsg(t, bft.MsgRoundChange, member, 10, 5), member)
			}
			if !waiting {
				require.Equal(t, int64(1), m.round.Int64())
				m.handleTimeout(&bft.View{Sequence: big.NewInt(10), Round: common.Big2})
			}
			require.Equal(t, int64(5), round())
			require.Equal(t, int64(5), m.round.Int64())
		})
	}
}

// A timeout of a height that is already stored does not end the round of the height
// after it, and a round that has ended does not start again.
func TestOutdatedRoundStart(t *testing.T) {
	block := newEmptyBlock(10, common.Hash{1})
	chain := &fakeChain{cfg: legacyConfig()}
	b, _ := newTestBackend(t, chain)
	chain.current = newIstanbulBlock(t, b, 9, common.Hash{1})
	useValidators(t, b, common.Address{0xaa}, b.address)
	msgs, unsubscribe := captureMessages(b)
	defer unsubscribe()
	for _, tc := range []struct{ current, started int64 }{{0, 0}, {3, 0}, {3, 2}} {
		m := newTestMachine(b, 10, tc.current, block, []common.Address{b.address})
		m.handleTimeout(&bft.View{Sequence: big.NewInt(9), Round: big.NewInt(5)})
		m.startNewRound(big.NewInt(tc.started))
		require.Equal(t, tc.current, m.round.Int64())
		require.NotNil(t, m.preprepare, "round %d started again", tc.started)
	}
	expectNoMessage(t, msgs)
}

// A message of a later height starts that height if the block before it is stored but
// its chain head event has not arrived yet.
func TestFutureMessageStartsStoredHeight(t *testing.T) {
	member := common.Address{0xaa}
	chain := &fakeChain{cfg: legacyConfig()}
	b, _ := newTestBackend(t, chain)
	chain.current = newIstanbulBlock(t, b, 9, common.Hash{1})
	useValidators(t, b, member, b.address, member)
	m := newTestMachine(b, 10, 0, nil, []common.Address{b.address, member})
	defer m.stopTimer()

	vote := subjectMsg(t, bft.MsgPrepare, member, 11, 0)
	require.ErrorIs(t, m.handleCheckedMsg(vote, member), errFutureMessage)
	require.Equal(t, int64(10), m.sequence.Int64())
	chain.current = newIstanbulBlock(t, b, 10, common.Hash{1})
	require.ErrorIs(t, m.handleCheckedMsg(vote, member), errFutureMessage)
	require.Equal(t, int64(11), m.sequence.Int64())
}

// Before the Permissionless fork, a node that locked a block commits to it again in
// a later round, as soon as it sees the proposal or a vote for it. It refuses any
// other proposal.
func TestLockedNodeBeforeFork(t *testing.T) {
	proposer := common.Address{0xaa}
	for _, tc := range []struct {
		name   string
		handle func(t *testing.T, m *machine, key *ecdsa.PrivateKey, locked bft.Proposal) error
		code   uint64
		state  uint64
	}{
		{"locked block", func(t *testing.T, m *machine, _ *ecdsa.PrivateKey, locked bft.Proposal) error {
			m.state = stateAcceptRequest
			return m.handlePreprepare(preprepareMsg(t, 10, 1, m, locked), proposer)
		}, bft.MsgCommit, statePrepared},
		{"PREPARE for the locked block", func(t *testing.T, m *machine, _ *ecdsa.PrivateKey, _ bft.Proposal) error {
			return m.handlePrepare(&wireMessage{Code: bft.MsgPrepare, Msg: mustEncode(t, m.subject()), Address: proposer}, proposer)
		}, bft.MsgCommit, statePrepared},
		{"COMMIT for the locked block", func(t *testing.T, m *machine, key *ecdsa.PrivateKey, locked bft.Proposal) error {
			seal := sealOver(t, key, istanbul.PrepareCommittedSeal(locked.Hash()))
			return m.handleCommit(&wireMessage{Code: bft.MsgCommit, Msg: mustEncode(t, m.subject()), Address: m.b.address, CommittedSeal: seal}, m.b.address)
		}, bft.MsgCommit, statePrepared},
		{"another block", func(t *testing.T, m *machine, _ *ecdsa.PrivateKey, _ bft.Proposal) error {
			m.state = stateAcceptRequest
			return m.handlePreprepare(preprepareMsg(t, 10, 1, m, newIstanbulBlock(t, m.b, 10, common.Hash{2})), proposer)
		}, bft.MsgRoundChange, stateAcceptRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, key := newTestBackend(t, &fakeChain{cfg: legacyConfig(), current: newEmptyBlock(9, common.Hash{1})})
			useValidators(t, b, proposer, b.address, proposer)
			locked := newIstanbulBlock(t, b, 10, common.Hash{1})
			m := newTestMachine(b, 10, 1, locked, []common.Address{b.address, proposer})
			defer m.stopTimer()
			m.proposer = proposer
			m.lockHash()
			msgs, unsubscribe := captureMessages(b)
			defer unsubscribe()

			require.NoError(t, tc.handle(t, m, key, locked))
			require.Equal(t, tc.code, recvMessage(t, b, msgs).Code)
			require.Equal(t, tc.state, m.state)
			require.Equal(t, locked.Hash(), m.lockedHash)
		})
	}
}

// A block that cannot be finished releases the lock and starts a round change.
func TestFailedCommitReleasesLock(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig(), current: newEmptyBlock(9, common.Hash{1})})
	useValidators(t, b, b.address, b.address)
	m := newTestMachine(b, 10, 0, newEmptyBlock(10, common.Hash{1}), []common.Address{b.address}) // no room for seals in its header
	defer m.stopTimer()
	b.currentView.Store(m.currentView())
	m.lockHash()
	msgs, unsubscribe := captureMessages(b)
	defer unsubscribe()

	m.doCommit()
	require.False(t, m.isHashLocked())
	require.Equal(t, uint64(bft.MsgRoundChange), recvMessage(t, b, msgs).Code)
}
