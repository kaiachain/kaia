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
	"github.com/kaiachain/kaia/crypto"
	"github.com/stretchr/testify/assert"
)

// A view whose round does not fit in uint64 is invalid for every
// message code.
func TestDevParity_CheckMessageRejectsOversizedRound(t *testing.T) {
	b, key := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	m := newTestMachine(b, 10, 0, nil, []common.Address{crypto.PubkeyToAddress(key.PublicKey)})
	huge := new(big.Int).Lsh(big.NewInt(1), 64)
	for _, code := range []uint64{bft.MsgPreprepare, bft.MsgPrepare, bft.MsgCommit, bft.MsgRoundChange} {
		assert.ErrorIs(t, m.checkMessage(code, &bft.View{Sequence: big.NewInt(10), Round: huge}), bft.ErrInvalidMessage, "code %d", code)
	}
}
