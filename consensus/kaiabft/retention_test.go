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

	"github.com/golang/mock/gomock"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus/bft"
	"github.com/kaiachain/kaia/crypto"
	"github.com/kaiachain/kaia/kaiax/valset"
	valset_mock "github.com/kaiachain/kaia/kaiax/valset/mock"
	"github.com/kaiachain/kaia/params"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Future messages are retained per sender only, within a sequence
// window and a per-sender count, with a single PRE-PREPARE slot per sender.
func TestBacklogIsBounded(t *testing.T) {
	b, key := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	m := newTestMachine(b, 10, 0, nil, []common.Address{crypto.PubkeyToAddress(key.PublicKey)})
	src := common.HexToAddress("0x00000000000000000000000000000000000000bb")

	m.storeBacklog(subjectMsg(t, bft.MsgPrepare, src, 10+maxBacklogSequencesAhead+1, 0), src)
	assert.Zero(t, queuedMessages(m, src), "a sequence past the window is dropped")

	for i := 0; i < maxBacklogMessagesPerSender+5; i++ {
		m.storeBacklog(subjectMsg(t, bft.MsgPrepare, src, 11, int64(i)), src)
	}
	assert.Equal(t, maxBacklogMessagesPerSender, queuedMessages(m, src))

	ppAt := func(round int64) *wireMessage {
		pp := &bft.Preprepare{View: &bft.View{Sequence: big.NewInt(11), Round: big.NewInt(round)}, Proposal: newEmptyBlock(11, common.Hash{1})}
		return &wireMessage{Code: bft.MsgPreprepare, Msg: mustEncode(t, pp), Address: src}
	}
	m.storeBacklog(ppAt(1), src)
	m.storeBacklog(ppAt(2), src)
	m.storeBacklog(ppAt(0), src)
	require.Contains(t, m.backlogPreprepares, src)
	assert.Equal(t, int64(2), m.backlogPreprepares[src].view.Round.Int64(), "only a higher view replaces the retained PRE-PREPARE")
}

// ROUND CHANGE retention is limited to a round window and to one message per
// committee member in a round, which is more than a quorum.
func TestRoundChangeRetentionIsBounded(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	members := []common.Address{{0xa}, {0xb}, {0xc}}
	other := common.Address{0xd}
	m := newTestMachine(b, 10, 0, nil, members)
	m.qualified = valset.NewAddressSet(append(members, other))
	m.requiredMessageCount = 2

	tooFar := big.NewInt(maxRoundChangeRoundsAhead + 1)
	assert.ErrorIs(t, m.checkRoundChange(tooFar, subjectMsg(t, bft.MsgRoundChange, members[0], 10, tooFar.Int64())), errRoundChangeTooFar)

	for i, member := range members {
		msg := subjectMsg(t, bft.MsgRoundChange, member, 10, 1)
		require.NoError(t, m.checkRoundChange(big.NewInt(1), msg))
		n, err := m.addRoundChange(big.NewInt(1), msg)
		require.NoError(t, err)
		assert.Equal(t, i+1, n)
	}
	msg := subjectMsg(t, bft.MsgRoundChange, other, 10, 1)
	assert.ErrorIs(t, m.checkRoundChange(big.NewInt(1), msg), errRoundChangeLimit)
}

// PREPARE, COMMIT and ROUND CHANGE are size-bounded before any
// retention path.
func TestSubjectMessageSizeIsBounded(t *testing.T) {
	b, key := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	self := crypto.PubkeyToAddress(key.PublicKey)
	m := newTestMachine(b, 10, 0, nil, []common.Address{self})
	for _, code := range []uint64{bft.MsgPrepare, bft.MsgCommit, bft.MsgRoundChange} {
		oversized := &wireMessage{Code: code, Msg: make([]byte, maxSubjectMessageBytes+1), Address: self}
		assert.ErrorIs(t, m.handleCheckedMsg(oversized, self), errMessageTooLarge, "code %d", code)
	}
	// A PRE-PREPARE carries a block and is exempt from the subject size limit.
	bigPreprepare := &wireMessage{Code: bft.MsgPreprepare, Msg: make([]byte, maxSubjectMessageBytes+1), Address: self}
	assert.NoError(t, checkMessageSize(bigPreprepare, b.isPermissionlessAt))
}

// A message larger than the P2P limit is neither accepted nor sent.
func TestP2PMessageSizeLimit(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	m := newTestMachine(b, 10, 0, nil, []common.Address{b.address})
	preprepare := func(dataSize uint64) *wireMessage {
		tx := types.NewTransaction(0, common.Address{1}, common.Big0, params.TxGas, common.Big1, make([]byte, dataSize))
		block := types.NewBlock(newEmptyBlock(10, common.Hash{1}).Header(), []*types.Transaction{tx}, nil)
		msg := preprepareMsg(t, 10, 0, m, block)
		msg.Address, msg.Signature = b.address, make([]byte, crypto.SignatureLength)
		return msg
	}
	size := func(msg *wireMessage) uint64 {
		payload, err := msg.PayloadForFork(b.isPermissionlessAt)
		require.NoError(t, err)
		return consensusP2PMessageSize(payload)
	}
	largest := uint64(maxConsensusP2PMessageBytes - 1024)
	largest += maxConsensusP2PMessageBytes - size(preprepare(largest))

	msgs, unsubscribe := captureMessages(b)
	defer unsubscribe()
	msg := preprepare(largest)
	require.EqualValues(t, maxConsensusP2PMessageBytes, size(msg))
	require.NoError(t, checkMessageSize(msg, b.isPermissionlessAt))
	m.broadcastMsg(msg)
	recvMessage(t, b, msgs)

	msg = preprepare(largest + 1)
	require.ErrorIs(t, checkMessageSize(msg, b.isPermissionlessAt), errMessageTooLarge)
	m.broadcastMsg(msg)
	expectNoMessage(t, msgs)
}

// The round-change window follows the round a node catches up to.
func TestRoundChangeWindowFollowsCatchUp(t *testing.T) {
	ctrl := gomock.NewController(t)
	b, key := newTestBackend(t, &fakeChain{cfg: legacyConfig(), current: newEmptyBlock(9, common.Hash{})})
	self := crypto.PubkeyToAddress(key.PublicKey)
	m := newTestMachine(b, 10, 0, nil, []common.Address{self})
	mValset := valset_mock.NewMockValsetModule(ctrl)
	mValset.EXPECT().GetProposer(gomock.Any(), gomock.Any()).Return(self, nil).AnyTimes()
	b.valsetModule = mValset

	m.catchUpRound(&bft.View{Sequence: big.NewInt(10), Round: big.NewInt(5)})
	defer m.stopTimer()
	msg := subjectMsg(t, bft.MsgRoundChange, self, 10, 5+maxRoundChangeRoundsAhead)
	assert.NoError(t, m.checkRoundChange(big.NewInt(5+maxRoundChangeRoundsAhead), msg))
	msg = subjectMsg(t, bft.MsgRoundChange, self, 10, 6+maxRoundChangeRoundsAhead)
	assert.ErrorIs(t, m.checkRoundChange(big.NewInt(6+maxRoundChangeRoundsAhead), msg), errRoundChangeTooFar)
}

// Delivering retained messages releases the sender's budget, so a sender is
// not locked out after maxBacklogMessagesPerSender messages.
func TestProcessBacklogReleasesSenderBudget(t *testing.T) {
	b, key := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	m := newTestMachine(b, 10, 0, nil, []common.Address{crypto.PubkeyToAddress(key.PublicKey)})
	src := common.HexToAddress("0x00000000000000000000000000000000000000bb")
	for i := 0; i < maxBacklogMessagesPerSender; i++ {
		m.storeBacklog(subjectMsg(t, bft.MsgPrepare, src, 11, 0), src)
	}
	require.Equal(t, maxBacklogMessagesPerSender, queuedMessages(m, src))

	// Move to the view the messages belong to; they are no longer future.
	m.sequence, m.round, m.state = big.NewInt(11), big.NewInt(0), statePreprepared
	m.processBacklog()
	assert.Zero(t, queuedMessages(m, src))
	assert.NotContains(t, m.backlogs, src)

	m.storeBacklog(subjectMsg(t, bft.MsgPrepare, src, 12, 0), src)
	assert.Equal(t, 1, queuedMessages(m, src), "the sender can queue again")
}

// queuedMessages returns the number of PREPARE, COMMIT and ROUND CHANGE messages
// retained for a sender.
func queuedMessages(m *machine, src common.Address) int {
	if queue := m.backlogs[src]; queue != nil {
		return queue.Size()
	}
	return 0
}
