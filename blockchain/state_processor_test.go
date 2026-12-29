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

package blockchain

import (
	"math/big"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kaiachain/kaia/blockchain/state"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/params"
	"github.com/kaiachain/kaia/storage/database"
	"github.com/stretchr/testify/require"
)

// FinalizeState derives the roots of the body while it computes the state root. The
// block must be the one that NewBlock makes.
func TestFinalizeStateMatchesNewBlock(t *testing.T) {
	processor, statedb, header, tx, receipt := newFinalizeFixture(t)
	for _, txs := range []types.Transactions{nil, {tx}} {
		receipts := types.Receipts{receipt}[:len(txs)]
		block, err := processor.FinalizeState(header, statedb, txs, receipts)
		require.NoError(t, err)
		require.Equal(t, statedb.IntermediateRoot(true), block.Root())
		require.Equal(t, types.NewBlock(header, txs, receipts).Header(), block.Header())
		require.Equal(t, types.NewBlock(header, txs, receipts).Transactions(), block.Transactions())
	}
}

// A panic in either part of FinalizeState reaches the caller.
func TestFinalizeStatePanic(t *testing.T) {
	processor, statedb, header, tx, receipt := newFinalizeFixture(t)
	require.Panics(t, func() {
		processor.FinalizeState(header, statedb, types.Transactions{tx}, types.Receipts{nil})
	})

	// FinalizeState waits for the goroutine if the state root panics.
	oldDerive := types.DeriveShaImpl
	defer func() { types.DeriveShaImpl = oldDerive }()
	started, release, finished := make(chan struct{}), make(chan struct{}), atomic.Bool{}
	types.DeriveShaImpl = func(list types.DerivableList, num *big.Int) common.Hash {
		if _, ok := list.(types.Receipts); ok {
			finished.Store(true)
			return common.Hash{}
		}
		close(started)
		<-release
		return common.Hash{}
	}
	statedb.SetBalance(common.Address{1}, big.NewInt(-1)) // cannot be encoded
	go func() {
		<-started
		time.Sleep(20 * time.Millisecond)
		close(release)
	}()
	require.Panics(t, func() {
		processor.FinalizeState(header, statedb, types.Transactions{tx}, types.Receipts{receipt})
	})
	require.True(t, finished.Load())
}

func newFinalizeFixture(t *testing.T) (*StateProcessor, *state.StateDB, *types.Header, *types.Transaction, *types.Receipt) {
	statedb, err := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	require.NoError(t, err)
	statedb.AddBalance(common.Address{1}, common.Big1)
	header := &types.Header{Number: big.NewInt(1), BlockScore: common.Big1, Time: common.Big1}
	tx := types.NewTransaction(0, common.Address{1}, common.Big1, params.TxGas, common.Big1, nil)
	receipt := types.NewReceipt(types.ReceiptStatusSuccessful, tx.Hash(), params.TxGas)
	receipt.Logs = []*types.Log{{Address: common.Address{2}, Topics: []common.Hash{{3}}}}
	return NewStateProcessor(&params.ChainConfig{}, nil), statedb, header, tx, receipt
}
