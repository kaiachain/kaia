// Modifications Copyright 2024 The Kaia Authors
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

package consensus

import (
	"context"
	"time"

	"github.com/kaiachain/kaia/blockchain/state"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/blockchain/vm"
	"github.com/kaiachain/kaia/event"
)

// ExecutionResult contains the results of executing a batch of transactions.
type ExecutionResult struct {
	// State is the state database after execution
	State *state.StateDB
	// Receipts contains the receipts of all executed transactions
	Receipts types.Receipts
	// Logs contains all logs emitted during execution
	Logs []*types.Log
	// UsedGas is the total gas used by all transactions
	UsedGas uint64
	// Txs contains the executed transactions
	Txs []*types.Transaction
	// InternalTxTraces contains one trace for each transaction in a result of
	// ProcessBlock, and is nil in a result of Execute. The traces are nil unless
	// vm.Config.EnableInternalTxTracing is set.
	InternalTxTraces []*vm.InternalTxTrace
	// Block is the finalized block (set after FinalizeState is called)
	Block *types.Block

	// Timing information
	ExecuteTime  time.Duration // Time spent executing transactions
	FinalizeTime time.Duration // Time spent finalizing the block
	SealTime     time.Duration // Time spent in consensus (Seal)

	// ProcessStats timestamps — set by ProcessBlock to mirror
	// blockchain.ProcessStats so speculative cache can forward them.
	BeforeApplyTxs time.Time
	AfterApplyTxs  time.Time
	AfterFinalize  time.Time
}

// Transactions returns the executed transactions.
func (r *ExecutionResult) Transactions() []*types.Transaction {
	return r.Txs
}

// Executor is responsible for executing transactions and managing state transitions.
// It separates the transaction execution logic from the worker, allowing for cleaner
// architecture and better testability.
//
//go:generate mockgen -destination=./mocks/executor_mock.go -package=mocks github.com/kaiachain/kaia/consensus Executor
type Executor interface {
	// ResetWithState initializes the executor with a pre-existing state and header.
	ResetWithState(statedb *state.StateDB, header *types.Header) error

	// Execute executes a batch of transactions and returns the execution result.
	// mux is used to post PendingLogsEvent and PendingStateEvent for APIs.
	Execute(txs *types.TransactionsByPriceAndNonce, mux *event.TypeMux) (*ExecutionResult, error)

	// ProcessBlock executes the given transaction list in the provided
	// order without re-sorting. This is the path validators use during
	// speculative execution of a received pre-prepare: they must replay the
	// exact order encoded in the proposer's block body. ctx aborts execution
	// between transactions when the speculative result is no longer needed.
	// The returned state is already finalized: do not call FinalizeState on
	// the result.
	ProcessBlock(ctx context.Context, txs []*types.Transaction) (*ExecutionResult, error)

	// FinalizeState runs post-transaction state modifications and assembles final block.
	FinalizeState(result *ExecutionResult) (*types.Block, error)

	// Clone returns a fresh Executor that shares immutable configuration
	// (chain, config, signer, node address) but carries its own mutable
	// execution state. The clone starts uninitialized — the caller must
	// invoke ResetWithState before Execute/ProcessBlock.
	Clone() Executor
}
