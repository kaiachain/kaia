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
	"sync"
	"time"

	"github.com/kaiachain/kaia/blockchain/state"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/blockchain/vm"
	"github.com/kaiachain/kaia/common"
	kaiametrics "github.com/kaiachain/kaia/metrics"
	"github.com/rcrowley/go-metrics"
)

// Metrics of the imports that found an entry for their block in the cache.
var (
	specHitCounter     = metrics.NewRegisteredCounter("chain/speculative/hits", nil)
	specTimeoutCounter = metrics.NewRegisteredCounter("chain/speculative/timeouts", nil) // the execution took too long
	specFailureCounter = metrics.NewRegisteredCounter("chain/speculative/failures", nil) // it failed or was cancelled
	specRefusalCounter = metrics.NewRegisteredCounter("chain/speculative/refusals", nil) // the import refused its result
	specWaitTimer      = kaiametrics.NewRegisteredHybridTimer("chain/speculative/wait", nil)
)

// SpeculativeResult holds the outputs of StateProcessor.Process, cached so
// that InsertChain can skip re-execution when the cache hits.
//
// The producer MUST populate this from Process() — the same function that
// InsertChain calls on the normal path. This guarantees identical results
// including FinalizeState effects (block rewards, state root). Do NOT
// mirror Process() manually; call it directly.
//
// The producer MUST open the parent state with PrunableStateAt. With StateAt
// the result passes the import, but live pruning never learns which trie nodes
// the block made obsolete, and they stay in the database.
//
// The import checks State, UsedGas, Bloom and ReceiptHash against the header.
// It does not derive Bloom and ReceiptHash again, so nothing checks Receipts
// and Logs: the import stores and publishes them as given. The producer MUST
// therefore compute Bloom and ReceiptHash from this same Receipts slice, and
// MUST NOT change the result, or any receipt or log it points to, after it
// calls Complete. From that call on the result belongs to the cache.
type SpeculativeResult struct {
	State            *state.StateDB
	Receipts         types.Receipts
	Logs             []*types.Log
	UsedGas          uint64
	InternalTxTraces []*vm.InternalTxTrace
	ProcessStats     ProcessStats // timing from speculative Process() call

	// Pre-computed validation fields — computed once during speculative
	// execution to avoid redundant O(n) derivation in ValidateState.
	Bloom       types.Bloom
	ReceiptHash common.Hash
}

// speculativeEntry is the internal cache slot. It acts as a future:
// the producer fills result/err and closes done to signal readiness.
// Thread safety: result and err are written before done is closed.
// The Go memory model guarantees that a channel close happens-before
// a receive on that channel completes, so readers see the writes.
type speculativeEntry struct {
	blockHash common.Hash
	once      sync.Once
	done      chan struct{}
	result    *SpeculativeResult // set before closing done
	err       error              // set before closing done
}

// Complete fills the entry's result and signals waiters.
// Safe to call multiple times — only the first call takes effect.
func (e *speculativeEntry) Complete(result *SpeculativeResult, err error) {
	e.once.Do(func() {
		e.result = result
		e.err = err
		close(e.done)
	})
}

// SpeculativeResultCache is a single-entry cache for speculative execution
// results. Within a consensus sequence, only the latest round's proposed
// block matters (round changes discard earlier proposals), so a single
// slot keyed by block hash is sufficient. See the analysis:
//
//   - Within a sequence: each round change overwrites the stale entry.
//   - Cross-sequence: speculative execution of block N+1 cannot start until
//     InsertChain(N) commits N's state, so there is no concurrent overlap.
//
// Thread safety: Reserve is called by the consensus goroutine;
// TryGet is called by the chain insertion goroutine. Both are
// synchronized by mu. The done channel provides the handoff between
// the producer (speculative executor) and the consumer (InsertChain).
type SpeculativeResultCache struct {
	mu    sync.Mutex
	entry *speculativeEntry
	hits  uint64
}

// NewSpeculativeResultCache creates a new single-entry speculative cache.
func NewSpeculativeResultCache() *SpeculativeResultCache {
	return &SpeculativeResultCache{}
}

// Reserve creates a new cache entry for the given block hash and returns it.
// The caller (speculative executor) must populate entry via Complete when
// execution finishes.
//
// If an existing entry is present (e.g., from a previous round), it is
// replaced. A waiter on the old entry still gets its result if the producer
// completes it within the timeout of TryGet.
func (c *SpeculativeResultCache) Reserve(hash common.Hash) *speculativeEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := &speculativeEntry{
		blockHash: hash,
		done:      make(chan struct{}),
	}
	c.entry = e
	return e
}

// TryGet attempts to retrieve a cached result for the given block hash.
//
// Returns non-nil if a completed result is cached for the hash. The caller
// must validate the result against the block before using it, and count it
// with markHit only then. Returns nil on:
//   - no entry exists
//   - hash mismatch (entry is for a different block)
//   - entry is in-flight and does not complete within timeout
//   - entry completed with an error
//
// Pass timeout <= 0 for a non-blocking check: returns the result only if
// execution already completed. InsertChain passes a positive timeout and
// waits while it holds the chain mutex.
//
// A returned result is removed from the cache, whether or not the caller
// goes on to use it.
func (c *SpeculativeResultCache) TryGet(hash common.Hash, timeout time.Duration) *SpeculativeResult {
	c.mu.Lock()
	e := c.entry
	c.mu.Unlock()

	if e == nil || e.blockHash != hash {
		return nil
	}

	defer func(start time.Time) { specWaitTimer.Update(time.Since(start)) }(time.Now())

	// Wait for the entry to complete or timeout.
	if timeout <= 0 {
		// Non-blocking: only succeed if already done.
		select {
		case <-e.done:
		default:
			return nil
		}
	} else {
		select {
		case <-e.done:
		case <-time.After(timeout):
			specTimeoutCounter.Inc(1)
			return nil
		}
	}

	if e.err != nil {
		specFailureCounter.Inc(1)
		return nil
	}

	c.mu.Lock()
	// Only clear if the entry hasn't been replaced by a new Reserve.
	if c.entry == e {
		c.entry = nil
	}
	c.mu.Unlock()

	return e.result
}

// HasResult reports whether the cache holds the result of a finished execution of
// the block, which a new Reserve would discard.
func (c *SpeculativeResultCache) HasResult(hash common.Hash) bool {
	c.mu.Lock()
	e := c.entry
	c.mu.Unlock()
	if e == nil || e.blockHash != hash {
		return false
	}
	select {
	case <-e.done:
		return e.err == nil
	default:
		return false
	}
}

// Clear removes the current entry. Safe to call when no entry exists.
func (c *SpeculativeResultCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entry = nil
}

// markHit counts a cached result that passed validation and replaced the
// execution of its block.
func (c *SpeculativeResultCache) markHit() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hits++
	specHitCounter.Inc(1)
}

// Hits returns the number of cached results that InsertChain validated and
// used in place of executing the block. A result that TryGet returned but
// that failed validation is not a hit.
func (c *SpeculativeResultCache) Hits() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits
}
