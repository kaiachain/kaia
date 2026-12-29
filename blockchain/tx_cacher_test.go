// Copyright 2024 The Kaia Authors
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

package blockchain

import (
	"errors"
	"math/big"
	"testing"

	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/crypto"
	"github.com/kaiachain/kaia/rlp"
	"github.com/stretchr/testify/require"
)

// cachedSenderSigner takes any cached sender and recovers none.
type cachedSenderSigner struct{ types.Signer }

func (cachedSenderSigner) IsCompatibleWith(types.Signer, *types.Transaction) bool { return true }

func (cachedSenderSigner) Sender(*types.Transaction) (common.Address, error) {
	return common.Address{}, errors.New("no cached sender")
}

// The sender of a pooled transaction is copied, and a worker recovers the others.
func TestWarmSenders(t *testing.T) {
	original := senderCacher
	defer func() { senderCacher = original }()
	senderCacher = &txSenderCacher{threads: 1, tasks: make(chan *txSenderCacherRequest, 1)} // no worker

	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	signer := types.LatestSignerForChainID(common.Big1)
	// received returns the transaction like a block from the network has it.
	received := func(nonce uint64) (pooled, received *types.Transaction) {
		tx, err := types.SignTx(types.NewTransaction(nonce, common.Address{1}, common.Big0, 21000, big.NewInt(1), nil), signer, key)
		require.NoError(t, err)
		_, err = types.Sender(signer, tx)
		require.NoError(t, err)
		data, err := rlp.EncodeToBytes(tx)
		require.NoError(t, err)
		received = new(types.Transaction)
		require.NoError(t, rlp.DecodeBytes(data, received))
		return tx, received
	}
	pooled, first := received(0)
	_, second := received(1)

	block := types.NewBlockWithHeader(&types.Header{Number: common.Big1}).WithBody(types.Transactions{first, second})
	WarmSenders(signer, block, func(hash common.Hash) *types.Transaction {
		if hash == pooled.Hash() {
			return pooled
		}
		return nil
	})
	sender, err := types.Sender(cachedSenderSigner{signer}, first)
	require.NoError(t, err)
	require.Equal(t, crypto.PubkeyToAddress(key.PublicKey), sender)
	_, err = types.Sender(cachedSenderSigner{signer}, second)
	require.Error(t, err)
	require.Contains(t, (<-senderCacher.tasks).txs, second)
}
