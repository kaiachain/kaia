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
	"math/big"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus/bft"
	"github.com/kaiachain/kaia/consensus/istanbul"
	"github.com/kaiachain/kaia/crypto"
	valset_mock "github.com/kaiachain/kaia/kaiax/valset/mock"
	"github.com/kaiachain/kaia/params"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A COMMIT whose seal is not the sender's signature over the
// committed-seal preimage is rejected and never retained.
func TestHandleCommitVerifiesSeal(t *testing.T) {
	b, key := newTestBackend(t, &fakeChain{cfg: permissionlessConfig()})
	self := crypto.PubkeyToAddress(key.PublicKey)
	otherKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	block := newEmptyBlock(10, common.Hash{1})
	m := newTestMachine(b, 10, 1, block, []common.Address{self})
	sub := m.subject()

	bad := &wireMessage{
		Code: bft.MsgCommit, Msg: mustEncode(t, sub), Address: self,
		CommittedSeal: sealOver(t, otherKey, istanbul.PrepareCommittedSealWithRound(sub.Digest, 1)),
	}
	assert.ErrorIs(t, m.handleCommit(bad, self), errInvalidCommittedSeal)
	assert.Equal(t, 0, m.commits.Size())

	legacySeal := &wireMessage{
		Code: bft.MsgCommit, Msg: mustEncode(t, sub), Address: self,
		CommittedSeal: sealOver(t, key, istanbul.PrepareCommittedSeal(sub.Digest)),
	}
	assert.ErrorIs(t, m.handleCommit(legacySeal, self), errInvalidCommittedSeal, "post-fork seals must bind the round")

	good := &wireMessage{
		Code: bft.MsgCommit, Msg: mustEncode(t, sub), Address: self,
		CommittedSeal: sealOver(t, key, istanbul.PrepareCommittedSealWithRound(sub.Digest, 1)),
	}
	assert.NoError(t, m.handleCommit(good, self))
	assert.Equal(t, 1, m.commits.Size())
}

// Before the Permissionless fork the COMMIT seal is the legacy one: a legacy
// seal is accepted and a round-bound seal is not.
func TestHandleCommitUsesLegacySealBeforeFork(t *testing.T) {
	b, key := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	self := crypto.PubkeyToAddress(key.PublicKey)
	m := newTestMachine(b, 10, 1, newEmptyBlock(10, common.Hash{1}), []common.Address{self})
	sub := m.subject()

	roundBound := &wireMessage{
		Code: bft.MsgCommit, Msg: mustEncode(t, sub), Address: self,
		CommittedSeal: sealOver(t, key, istanbul.PrepareCommittedSealWithRound(sub.Digest, 1)),
	}
	assert.ErrorIs(t, m.handleCommit(roundBound, self), errInvalidCommittedSeal)

	legacy := &wireMessage{
		Code: bft.MsgCommit, Msg: mustEncode(t, sub), Address: self,
		CommittedSeal: sealOver(t, key, istanbul.PrepareCommittedSeal(sub.Digest)),
	}
	assert.NoError(t, m.handleCommit(legacy, self))
	assert.Equal(t, 1, m.commits.Size())
}

// A block is committed with the seals of a quorum, not earlier. Its header names the
// round of the decision.
func TestCommitNeedsQuorum(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	keys, validators := make([]*ecdsa.PrivateKey, 4), make([]common.Address, 4)
	for i := range keys {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		keys[i], validators[i] = key, crypto.PubkeyToAddress(key.PublicKey)
	}
	block := newIstanbulBlock(t, b, 10, common.Hash{1})
	m := newTestMachine(b, 10, 3, block, validators)
	m.state, m.requiredMessageCount = statePrepared, 3
	b.currentView.Store(m.currentView())
	commitCh := b.initSealState(10, block.Hash())

	for i, key := range keys[:3] {
		require.Empty(t, commitCh, "committed with %d seals", i)
		msg := &wireMessage{
			Code: bft.MsgCommit, Msg: mustEncode(t, m.subject()), Address: validators[i],
			CommittedSeal: sealOver(t, key, istanbul.PrepareCommittedSeal(block.Hash())),
		}
		require.NoError(t, m.handleCommit(msg, validators[i]))
	}
	require.Equal(t, stateCommitted, m.state)
	header := (<-commitCh).Block.Header()
	committers, err := b.sealer.Committers(header)
	require.NoError(t, err)
	require.ElementsMatch(t, validators[:3], committers)
	round, err := b.sealer.Round(header)
	require.NoError(t, err)
	require.EqualValues(t, 3, round)
}

// The seal format changes exactly at the fork height of the message, whatever
// height the node is at.
func TestCommittedSealPreimageAtForkHeight(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: &params.ChainConfig{PermissionlessCompatibleBlock: big.NewInt(10)}})
	digest := common.Hash{1}
	legacy := append(digest.Bytes(), 2)
	for seq, want := range map[int64][]byte{9: legacy, 10: append(digest.Bytes(), 2, 3), 11: append(digest.Bytes(), 2, 3)} {
		view := &bft.View{Sequence: big.NewInt(seq), Round: big.NewInt(3)}
		require.Equal(t, want, b.committedSealPreimage(view, digest), "height %d", seq)
	}
}

// A PRE-PREPARE for a block that this node already stored is answered with a
// COMMIT for that block, not for the current proposal, if it comes from the proposer. After the fork the seal
// names the round, so only the round that this node stored is answered.
func TestCommitForStoredBlock(t *testing.T) {
	for _, tc := range []struct {
		name          string
		number, round int64
		otherSender   bool
		unknown       bool
		reply         bool
	}{
		{"before the fork", 9, 5, false, false, true},
		{"after the fork, stored round", 10, 0, false, false, true},
		{"after the fork, other round", 10, 5, false, false, false},
		{"from another node than its proposer", 9, 5, true, false, false},
		{"a block that is not stored", 9, 5, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := &fakeChain{cfg: &params.ChainConfig{PermissionlessCompatibleBlock: big.NewInt(10)}}
			b, _ := newTestBackend(t, chain)
			valsetModule := valset_mock.NewMockValsetModule(gomock.NewController(t))
			valsetModule.EXPECT().GetProposer(uint64(tc.number), uint64(tc.round)).Return(b.address, nil)
			b.valsetModule = valsetModule
			stored := newIstanbulBlock(t, b, tc.number, common.Hash{9})
			if !tc.unknown {
				chain.headers = map[common.Hash]*types.Header{stored.Hash(): stored.Header()}
			}
			m := newTestMachine(b, 12, 0, newEmptyBlock(12, common.Hash{1}), []common.Address{b.address})
			m.proposer = b.address
			msgs, unsubscribe := captureMessages(b)
			defer unsubscribe()

			src := b.address
			if tc.otherSender {
				src = common.Address{1}
			}
			err := m.handlePreprepare(preprepareMsg(t, tc.number, tc.round, m, stored), src)
			if !tc.reply {
				require.ErrorIs(t, err, errOldMessage)
				expectNoMessage(t, msgs)
				return
			}
			require.NoError(t, err)
			msg := recvMessage(t, b, msgs)
			require.EqualValues(t, bft.MsgCommit, msg.Code)
			var sub bft.Subject
			require.NoError(t, msg.Decode(&sub))
			require.Equal(t, stored.Hash(), sub.Digest)
			require.Zero(t, big.NewInt(tc.round).Cmp(sub.View.Round))
			preimage := append(stored.Hash().Bytes(), 2)
			if tc.number >= 10 {
				preimage = append(preimage, byte(tc.round))
			}
			require.True(t, recovers(preimage, msg.CommittedSeal, b.address))
		})
	}
}
