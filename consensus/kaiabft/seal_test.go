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

	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus/bft"
	"github.com/kaiachain/kaia/consensus/istanbul"
	"github.com/kaiachain/kaia/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A COMMIT whose seal is not the sender's signature over the
// committed-seal preimage is rejected and never retained.
func TestDevParity_HandleCommitVerifiesSeal(t *testing.T) {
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

// The seal preimage is the digest, the COMMIT code 2 and, after the
// permissionless fork, the low byte of the round: the bytes verifySeals and
// istanbul validators recover committers from.
func TestDevParity_CommittedSealPreimageMatchesIstanbul(t *testing.T) {
	digest := common.HexToHash("0x1234")
	view := &bft.View{Sequence: big.NewInt(7), Round: big.NewInt(3)}

	want := append(digest.Bytes(), 0x02)

	legacy, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	assert.Equal(t, want, legacy.committedSealPreimage(view, digest))

	permissionless, _ := newTestBackend(t, &fakeChain{cfg: permissionlessConfig()})
	assert.Equal(t, append(want, 0x03), permissionless.committedSealPreimage(view, digest))
}

// Before the permissionless fork the COMMIT seal is the legacy one: a legacy
// seal is accepted and a round-bound seal is not.
func TestDevParity_HandleCommitUsesLegacySealBeforeFork(t *testing.T) {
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
