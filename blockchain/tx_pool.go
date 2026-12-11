// Modifications Copyright 2024 The Kaia Authors
// Modifications Copyright 2018 The klaytn Authors
// Copyright 2014 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.
//
// This file is derived from core/tx_pool.go (2018/06/04).
// Modified and improved for the klaytn development.
// Modified and improved for the Kaia development.

package blockchain

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/kaiachain/kaia/blockchain/state"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/common/prque"
	"github.com/kaiachain/kaia/event"
	"github.com/kaiachain/kaia/kaiax"
	"github.com/kaiachain/kaia/kaiax/gov"
	"github.com/kaiachain/kaia/kerrors"
	"github.com/kaiachain/kaia/params"
	"github.com/rcrowley/go-metrics"
)

const (
	// chainHeadChanSize is the size of channel listening to ChainHeadEvent.
	chainHeadChanSize = 10

	// txSlotSize is used to calculate how many data slots a single transaction
	// takes up based on its size. The slots are used as DoS protection, ensuring
	// that validating a new transaction remains a constant operation (in reality
	// O(maxslots), where max slots are 4 currently).
	txSlotSize = 32 * 1024

	// MaxTxDataSize is the maximum size a single transaction can have. This field has
	// non-trivial consequences: larger transactions are significantly harder and
	// more expensive to propagate; larger transactions also take more resources
	// to validate whether they fit into the pool or not.
	// TODO-Kaia: Change the name to clarify what it means. It means the max length of the transaction.
	MaxTxDataSize = 4 * txSlotSize // 128KB

	// demoteUnexecutablesFullValidationTxLimit is the number of txs will be fully validated in demoteUnexecutables.
	demoteUnexecutablesFullValidationTxLimit = 1000
	// txMsgCh is the number of list of transactions can be queued.
	txMsgChSize = 100
	// txFeedChSize is the number of transactions can be queued for event feed.
	txFeedChSize = 100
	// missingBlobSidecarsChSize is the number of missing blob sidecars can be queued for event feed.
	missingBlobSidecarsChSize = 100
)

var (
	evictionInterval    = time.Minute     // Time interval to check for evictable transactions
	statsReportInterval = 8 * time.Second // Time interval to report transaction pool stats

	txPoolIsFullErr = errors.New("txpool is full")

	errNotAllowedAnchoringTx = errors.New("locally anchoring chaindata tx is not allowed in this node")

	// ErrTxPoolOverflow is returned if the transaction pool is full and can't accept
	// another remote transaction.
	ErrTxPoolOverflow = errors.New("txpool is full")

	// ErrInflightTxLimitReached is returned when the maximum number of in-flight
	// transactions is reached for specific accounts.
	ErrInflightTxLimitReached = errors.New("in-flight transaction limit reached for delegated accounts")

	// ErrOutOfOrderTxFromDelegated is returned when the transaction with gapped
	// nonce received from the accounts with delegation or pending delegation.
	ErrOutOfOrderTxFromDelegated = errors.New("gapped-nonce tx from delegated accounts")

	// ErrAuthorityReserved is returned if a transaction has an authorization
	// signed by an address which already has in-flight transactions known to the
	// pool.
	ErrAuthorityReserved = errors.New("authority already reserved")

	// ErrFutureReplacePending is returned if a future transaction replaces a pending
	// one. Future transactions should only be able to replace other future transactions.
	ErrFutureReplacePending = errors.New("future transaction tries to replace pending")
)

var (
	// Metrics for the pending pool
	pendingDiscardCounter   = metrics.NewRegisteredCounter("txpool/pending/discard", nil)
	pendingReplaceCounter   = metrics.NewRegisteredCounter("txpool/pending/replace", nil)
	pendingRateLimitCounter = metrics.NewRegisteredCounter("txpool/pending/ratelimit", nil) // Dropped due to rate limiting
	pendingNofundsCounter   = metrics.NewRegisteredCounter("txpool/pending/nofunds", nil)   // Dropped due to out-of-funds

	// Metrics for the queued pool
	queuedDiscardCounter   = metrics.NewRegisteredCounter("txpool/queued/discard", nil)
	queuedReplaceCounter   = metrics.NewRegisteredCounter("txpool/queued/replace", nil)
	queuedRateLimitCounter = metrics.NewRegisteredCounter("txpool/queued/ratelimit", nil) // Dropped due to rate limiting
	queuedNofundsCounter   = metrics.NewRegisteredCounter("txpool/queued/nofunds", nil)   // Dropped due to out-of-funds

	// General tx metrics
	invalidTxCounter     = metrics.NewRegisteredCounter("txpool/invalid", nil)
	underpricedTxCounter = metrics.NewRegisteredCounter("txpool/underpriced", nil)
	refusedTxCounter     = metrics.NewRegisteredCounter("txpool/refuse", nil)
	slotsGauge           = metrics.NewRegisteredGauge("txpool/slots", nil)

	// Queue eviction metrics, split by path.
	queueCapEvictionCounter = metrics.NewRegisteredCounter("txpool/queued/capevict", nil)
	lifetimeEvictionCounter = metrics.NewRegisteredCounter("txpool/queued/lifetimeevict", nil)
)

// TxStatus is the current status of a transaction as seen by the pool.
type TxStatus uint

const (
	TxStatusUnknown TxStatus = iota
	TxStatusQueued
	TxStatusPending
	// for Les
	TxStatusIncluded
)

// blockChain provides the state of blockchain and current gas limit to do
// some pre checks in tx pool and event subscribers.
type blockChain interface {
	CurrentBlock() *types.Block
	GetBlock(hash common.Hash, number uint64) *types.Block
	StateAt(root common.Hash) (*state.StateDB, error)
	GetTxAndLookupInfo(txHash common.Hash) (*types.Transaction, common.Hash, uint64, uint64)

	SubscribeChainHeadEvent(ch chan<- ChainHeadEvent) event.Subscription
	SubscribeChainPreCommitEvent(ch chan<- ChainPreCommitEvent) event.Subscription
}

// TxPoolConfig are the configuration parameters of the transaction pool.
type TxPoolConfig struct {
	NoLocals           bool          // Whether local transaction handling should be disabled
	AllowLocalAnchorTx bool          // if this is true, the txpool allow locally submitted anchor transactions
	DenyRemoteTx       bool          // Denies remote transactions receiving from other peers
	Journal            string        // Journal of local transactions to survive node restarts
	JournalInterval    time.Duration // Time interval to regenerate the local transaction journal

	PriceLimit uint64 // Minimum gas price to enforce for acceptance into the pool
	PriceBump  uint64 // Minimum price bump percentage to replace an already existing transaction (nonce)

	ExecSlotsAccount    uint64 // Number of executable transaction slots guaranteed per account
	ExecSlotsAll        uint64 // Maximum number of executable transaction slots for all accounts
	NonExecSlotsAccount uint64 // Maximum number of non-executable transaction slots permitted per account
	NonExecSlotsAll     uint64 // Maximum number of non-executable transaction slots for all accounts

	KeepLocals bool          // Disables removing timed-out local transactions
	Lifetime   time.Duration // Maximum amount of time non-executable transaction are queued

	NoAccountCreation            bool // Whether account creation transactions should be disabled
	EnableSpamThrottlerAtRuntime bool // Enable txpool spam throttler at runtime

	BlobStorageConfig *BlobStorageConfig // Blob storage configuration
}

// DefaultTxPoolConfig contains the default configurations for the transaction
// pool.
var DefaultTxPoolConfig = TxPoolConfig{
	Journal:         "transactions.rlp",
	JournalInterval: time.Hour,

	PriceLimit: 1,
	PriceBump:  10,

	ExecSlotsAccount:    16,
	ExecSlotsAll:        4096,
	NonExecSlotsAccount: 64,
	NonExecSlotsAll:     1024,

	KeepLocals: false,
	Lifetime:   5 * time.Minute,
}

// sanitize checks the provided user configurations and changes anything that's
// unreasonable or unworkable.
func (config *TxPoolConfig) sanitize() TxPoolConfig {
	conf := *config
	if conf.JournalInterval < time.Second {
		logger.Error("Sanitizing invalid txpool journal time", "provided", conf.JournalInterval, "updated", time.Second)
		conf.JournalInterval = time.Second
	}
	if conf.PriceLimit < 1 {
		logger.Error("Sanitizing invalid txpool price limit", "provided", conf.PriceLimit, "updated", DefaultTxPoolConfig.PriceLimit)
		conf.PriceLimit = DefaultTxPoolConfig.PriceLimit
	}
	if conf.PriceBump < 1 {
		logger.Error("Sanitizing invalid txpool price bump", "provided", conf.PriceBump, "updated", DefaultTxPoolConfig.PriceBump)
		conf.PriceBump = DefaultTxPoolConfig.PriceBump
	}
	return conf
}

type GovModule interface {
	GetParamSet(blockNum uint64) gov.ParamSet
}

type MissingBlobSidecar struct {
	BlockNum *big.Int
	TxIndex  int
	TxHash   common.Hash
}

// TxPool contains all currently known transactions. Transactions
// enter the pool when they are received from the network or submitted
// locally. They exit the pool when they are included in the blockchain.
//
// The pool separates processable transactions (which can be applied to the
// current state) and future transactions. Transactions move between those
// two states over time as they are received and processed.
type TxPool struct {
	config            TxPoolConfig
	chainconfig       *params.ChainConfig
	chain             blockChain
	gasPrice          *big.Int // minimum required gasPrice = unitPrice (before Magma) or baseFee (since Magma)
	blobBaseFee       *big.Int // minimum required blobFee =  0 (before Osaka for nil safety) or blobBaseFee (since Osaka)
	txFeed            event.Feed
	scope             event.SubscriptionScope
	chainHeadCh       chan ChainHeadEvent
	chainHeadSub      event.Subscription
	chainPreCommitCh  chan ChainPreCommitEvent
	chainPreCommitSub event.Subscription
	signer            types.Signer
	mu                sync.RWMutex

	currentBlockNumber uint64         // Current block number
	currentState       *state.StateDB // Current state in the blockchain head
	// preCommitHead is the block the pool was last reset to from a pre-commit
	// snapshot. The chain may never store that block (its write can fail), so
	// the pool keeps it until the head event of the block confirms the write
	// or the pool is reset to another block. Protected by mu.
	preCommitHead *types.Block
	pendingNonce  map[common.Address]uint64 // Pending nonce tracking virtual nonces

	locals  *accountSet // Set of local transaction to exempt from eviction rules
	journal *txJournal  // Journal of local transaction to back up to disk

	// TODO-Kaia
	txMu sync.RWMutex

	pending map[common.Address]*txList   // All currently processable transactions
	queue   map[common.Address]*txList   // Queued but non-processable transactions
	beats   map[common.Address]time.Time // Last heartbeat from each known account
	all     *txLookup                    // All transactions to allow lookups
	priced  *txPricedList                // All transactions sorted by price

	// Running totals of |pending| and |queue| txs across all senders.
	// Protected by the same locks as pending/queue.
	pendingCount uint64
	queuedCount  uint64

	wg sync.WaitGroup // for shutdown sync

	txMsgCh  chan types.Transactions // A buffer for async tx intake via AddRemotes
	txFeedCh chan types.Transactions // A buffer for async tx event emission via txFeed

	missingBlobSidecarsCh chan *MissingBlobSidecar // A buffer for async missing blob sidecars event emission

	rules params.Rules // Fork indicator

	blobStorage *BlobStorage

	govModule GovModule

	modules []kaiax.TxPoolModule
}

// NewTxPool creates a new transaction pool to gather, sort and filter inbound
// transactions from the network.
func NewTxPool(config TxPoolConfig, chainconfig *params.ChainConfig, chain blockChain, govModule GovModule) *TxPool {
	// Sanitize the input to ensure no vulnerable gas prices are set
	config = (&config).sanitize()

	pset := govModule.GetParamSet(chain.CurrentBlock().NumberU64() + 1)

	// Create the transaction pool with its initial settings
	pool := &TxPool{
		config:                config,
		chainconfig:           chainconfig,
		chain:                 chain,
		signer:                types.LatestSignerForChainID(chainconfig.ChainID),
		pending:               make(map[common.Address]*txList),
		queue:                 make(map[common.Address]*txList),
		beats:                 make(map[common.Address]time.Time),
		all:                   newTxLookup(),
		pendingNonce:          make(map[common.Address]uint64),
		chainHeadCh:           make(chan ChainHeadEvent, chainHeadChanSize),
		chainPreCommitCh:      make(chan ChainPreCommitEvent, chainHeadChanSize),
		gasPrice:              new(big.Int).SetUint64(pset.UnitPrice),
		blobBaseFee:           new(big.Int).SetUint64(params.ZeroBaseFee),
		txMsgCh:               make(chan types.Transactions, txMsgChSize),
		txFeedCh:              make(chan types.Transactions, txFeedChSize),
		missingBlobSidecarsCh: make(chan *MissingBlobSidecar, missingBlobSidecarsChSize),
		govModule:             govModule,
	}
	pool.locals = newAccountSet(pool.signer)
	pool.priced = newTxPricedList(pool.all)
	// The event loop starts from the block the pool is reset to here, not
	// from a second read of the chain head.
	head := chain.CurrentBlock()
	pool.reset(nil, head.Header(), nil)

	// If local transactions and journaling is enabled, load from disk
	if !config.NoLocals && config.Journal != "" {
		pool.journal = newTxJournal(config.Journal)

		if err := pool.journal.load(pool.AddLocals); err != nil {
			logger.Error("Failed to load transaction journal", "err", err)
		}
		if err := pool.journal.rotate(pool.local(), pool.signer); err != nil {
			logger.Error("Failed to rotate transaction journal", "err", err)
		}
	}
	// Subscribe events from blockchain
	pool.chainHeadSub = pool.chain.SubscribeChainHeadEvent(pool.chainHeadCh)
	pool.chainPreCommitSub = pool.chain.SubscribeChainPreCommitEvent(pool.chainPreCommitCh)

	// Initialize blob storage
	if config.BlobStorageConfig != nil {
		pool.blobStorage = NewBlobStorage(*config.BlobStorageConfig)
	}

	// Start the event loop and return
	pool.wg.Add(3)
	go pool.loop(head)
	go pool.handleTxMsg()
	go pool.handleTxFeed()

	if config.EnableSpamThrottlerAtRuntime {
		if err := pool.StartSpamThrottler(DefaultSpamThrottlerConfig); err != nil {
			logger.Error("Failed to start spam throttler", "err", err)
		}
	}

	return pool
}

// loop is the transaction pool's main event loop, waiting for and reacting to
// outside blockchain events as well as for various reporting and transaction
// eviction events. head is the block NewTxPool reset the pool to; NewTxPool does
// not check whether that reset installed a state.
func (pool *TxPool) loop(head *types.Block) {
	defer pool.wg.Done()

	// Start the stats reporting and transaction eviction tickers
	var prevPending, prevQueued, prevStales int

	report := time.NewTicker(statsReportInterval)
	defer report.Stop()

	evict := time.NewTicker(evictionInterval)
	defer evict.Stop()

	journal := time.NewTicker(pool.config.JournalInterval)
	defer journal.Stop()

	// head is the cursor of this loop, the previous head for transaction
	// reorgs. It starts at the block NewTxPool reset the pool to and advances
	// on the events the loop handles. It can differ from the block of the
	// installed pool state: after a reset that failed or gave up before it
	// installed a state, and after a lockedReset from outside the loop (the
	// Redis block subscription and the RocksDB secondary update,
	// BlockSubscriptionLoop and CurrentBlockUpdateLoop in blockchain.go), which
	// installs a state without moving the cursor.

	// Keep waiting for and reacting to the various events
	for {
		select {
		// Handle ChainPreCommitEvent: reset early to the upcoming head. Only
		// direct children of the pool head qualify; anything else (reorg,
		// sync backlog) is left to the ChainHeadEvent path below.
		//
		// The event is sent before the block is written, and the write can
		// fail without the pool being told. The limits, local to this node:
		//  1. The pool stays on the state of the unwritten block until the
		//     next head event that passes the current-root check below and
		//     whose state can be read. That event moves it to the block the
		//     chain has and offers the transactions of the unwritten block
		//     to the pool again (see preCommitHead in reset).
		//  2. Transactions that the early reset dropped without their being
		//     in the block are not restored, for example one that competed
		//     with a transaction of the block for the same sender and nonce.
		//  3. A transaction that arrives in that window is checked against
		//     the state of the unwritten block, so a valid one can be
		//     refused. If it is a blob transaction and the block written
		//     instead includes it, its sidecar is not stored from this pool
		//     and the node reports it missing.
		case ev := <-pool.chainPreCommitCh:
			if ev.Block == nil || ev.State == nil || ev.Block.ParentHash() != head.Hash() {
				continue
			}
			pool.mu.Lock()
			// The head event stores sidecars by looking them up in this pool,
			// so it must run before a reset can evict their transactions.
			// Skip the early reset if the block contains a blob transaction
			// or the pool holds one, pending or queued. pool.mu is held
			// across the check and the reset so a blob transaction cannot
			// enter between them.
			if hasBlobTx(ev.Block) || pool.all.BlobCount() > 0 {
				pool.mu.Unlock()
				continue
			}
			pool.reset(head.Header(), ev.Block.Header(), ev.State)
			// Advance head only if the reset took effect, so a failed reset
			// is retried via the ChainHeadEvent path instead of deduped away.
			if pool.currentBlockNumber == ev.Block.NumberU64() {
				head = ev.Block
				// Remember the block: its head event is the only one that
				// does not need a reset of its own. Until the block is
				// written the chain cannot return it either, so a reset away
				// from it finds its transactions in this copy (see reset).
				pool.preCommitHead = ev.Block
			}
			pool.mu.Unlock()

		// Handle ChainHeadEvent
		case ev := <-pool.chainHeadCh:
			if ev.Block != nil {
				pool.saveAndPruneBlobStorage(ev.Block)
				pool.mu.Lock()
				// The reset is skipped only when this event confirms the block
				// the pool was reset to from its pre-commit snapshot and has
				// not left since. Every other head event goes on to the
				// current-root check and, if it passes, resets the pool, even
				// one for the block the loop is on already: the pool state
				// need not be that block's (start-up, a reset that gave up),
				// and only a reset brings it there.
				if pre := pool.preCommitHead; pre != nil && pre.Hash() == ev.Block.Hash() {
					// The block is written now, so the chain can return it
					// and the pool does not have to keep it any longer.
					pool.preCommitHead = nil
					head = ev.Block
					pool.mu.Unlock()
					continue
				}
				currBlock := pool.chain.CurrentBlock()
				if ev.Block.Root() != currBlock.Root() {
					pool.mu.Unlock()
					logger.Debug("block from ChainHeadEvent is different from the CurrentBlock",
						"receivedNum", ev.Block.NumberU64(), "receivedHash", ev.Block.Hash().String(),
						"currNum", currBlock.NumberU64(), "currHash", currBlock.Hash().String())
					continue
				}
				// If the state of the new head cannot be read, keep the old
				// head. The block is then not treated as done: its pre-commit
				// snapshot, which can arrive after this event, still applies,
				// and a later reset starts from the block the pool is on.
				if pool.reset(head.Header(), ev.Block.Header(), nil) {
					head = ev.Block
				}
				pool.mu.Unlock()
			}
		// Be unsubscribed due to system stopped
		case <-pool.chainHeadSub.Err():
			return
		case <-pool.chainPreCommitSub.Err():
			return

		// Handle stats reporting ticks
		case <-report.C:
			pool.mu.RLock()
			pending, queued := pool.stats()
			stales := pool.priced.stales
			pool.mu.RUnlock()

			if pending != prevPending || queued != prevQueued || stales != prevStales {
				logger.Debug("Transaction pool status report", "executable", pending, "queued", queued, "stales", stales)
				prevPending, prevQueued, prevStales = pending, queued, stales
				txPoolPendingGauge.Update(int64(pending))
				txPoolQueueGauge.Update(int64(queued))
			}

		// Handle inactive account transaction eviction
		case <-evict.C:
			pool.mu.Lock()
			for addr, beat := range pool.beats {
				// Skip local transactions from the eviction mechanism
				if pool.config.KeepLocals && pool.locals.contains(addr) {
					delete(pool.beats, addr)
					continue
				}

				// Any non-locals old enough should be removed
				if time.Since(beat) > pool.config.Lifetime {
					if pool.queue[addr] != nil {
						for _, tx := range pool.queue[addr].Flatten() {
							pool.removeTx(tx.Hash(), true)
							lifetimeEvictionCounter.Inc(1)
						}
					}
					delete(pool.beats, addr)
				}
			}
			pool.mu.Unlock()

		// Handle local transaction journal rotation
		case <-journal.C:
			if pool.journal != nil {
				pool.mu.Lock()
				if err := pool.journal.rotate(pool.local(), pool.signer); err != nil {
					logger.Error("Failed to rotate local tx journal", "err", err)
				}
				pool.mu.Unlock()
			}
		}
	}
}

// hasBlobTx reports whether the block contains a blob transaction.
func hasBlobTx(block *types.Block) bool {
	for _, tx := range block.Transactions() {
		if tx.Type() == types.TxTypeEthereumBlob {
			return true
		}
	}
	return false
}

// lockedReset is a wrapper around reset to allow calling it in a thread safe
// manner. Besides the tests it is called by the chain itself on nodes that
// follow another node's database: the Redis block subscription and the RocksDB
// secondary update loop (BlockChain.BlockSubscriptionLoop and
// BlockChain.CurrentBlockUpdateLoop). Those calls do not go through the pool's
// event loop.
func (pool *TxPool) lockedReset(oldHead, newHead *types.Header) {
	pool.mu.Lock()
	defer pool.mu.Unlock()

	pool.reset(oldHead, newHead, nil)
}

// reset retrieves the current state of the blockchain and ensures the content
// of the transaction pool is valid with regard to the chain state. A non-nil
// newState is used as the head state instead of StateAt (pre-commit path).
//
// The result tells the event loop whether to move on to newHead. It is false
// only when the state of newHead could not be read; the loop then keeps its
// old head, so that the pre-commit snapshot of the same block still applies
// and the next reset starts from the block the pool is on. In every other
// case it is true, even when the reset gave up early because the old branch
// could not be walked: the pool state is then left as it is and the loop
// moves on.
func (pool *TxPool) reset(oldHead, newHead *types.Header, newState *state.StateDB) bool {
	pool.txMu.Lock()
	var drops []common.Hash
	for _, module := range pool.modules {
		drops = append(drops, module.PreReset(oldHead, newHead)...)
	}
	pool.txMu.Unlock()

	for _, txHash := range drops {
		pool.removeTx(txHash, false)
	}

	// If we're reorging an old state, reinject all dropped transactions
	var reinject types.Transactions

	if oldHead != nil && oldHead.Hash() != newHead.ParentHash {
		// If the reorg is too deep, avoid doing it (will happen during fast sync)
		oldNum := oldHead.Number.Uint64()
		newNum := newHead.Number.Uint64()

		if depth := uint64(math.Abs(float64(oldNum) - float64(newNum))); depth > 64 {
			logger.Debug("Skipping deep transaction reorg", "depth", depth)
		} else {
			// Reorg seems shallow enough to pull in all transactions into memory
			var discarded, included types.Transactions

			var (
				rem = pool.chain.GetBlock(oldHead.Hash(), oldHead.Number.Uint64())
				add = pool.chain.GetBlock(newHead.Hash(), newHead.Number.Uint64())
			)
			if rem == nil && pool.preCommitHead != nil && pool.preCommitHead.Hash() == oldHead.Hash() {
				// The pool was reset to oldHead from its pre-commit snapshot
				// and the block was then not written, so the chain does not
				// have it. Its transactions left the pool at that reset. Walk
				// from the kept block, so that they are offered to the pool
				// again unless the new chain includes them.
				rem = pool.preCommitHead
			}
			if rem == nil {
				// This can happen if a setHead function is performed.
				// In this case we can simply discard the old head from the chain, and replace with newhead.

				// If newNum >= oldNum, then it's not a case of setHead.
				if newNum >= oldNum {
					logger.Error("Transaction pool reset with missing oldhead",
						"old", oldHead.Hash(), "oldnum", oldNum, "new", newHead.Hash(), "newnum", newNum)
					return true
				} else {
					// When setHead is performed, then oldHead becomes bigger than newHead, since newHead becomes rewinded blockNumber.
					// If that is the case, we don't have the lost transactions anymore, and
					// there's nothing to add
					logger.Warn("Skipping transaction reset caused by setHead",
						"old", oldHead.Hash(), "oldnum", oldNum, "new", newHead.Hash(), "newnum", newNum)
				}
			} else {
				for rem.NumberU64() > add.NumberU64() {
					discarded = append(discarded, rem.Transactions()...)
					if rem = pool.chain.GetBlock(rem.ParentHash(), rem.NumberU64()-1); rem == nil {
						logger.Error("Unrooted old chain seen by tx pool", "block", oldHead.Number, "hash", oldHead.Hash())
						return true
					}
				}
				for add.NumberU64() > rem.NumberU64() {
					included = append(included, add.Transactions()...)
					if add = pool.chain.GetBlock(add.ParentHash(), add.NumberU64()-1); add == nil {
						logger.Error("Unrooted new chain seen by tx pool", "block", newHead.Number, "hash", newHead.Hash())
						return true
					}
				}
				for rem.Hash() != add.Hash() {
					discarded = append(discarded, rem.Transactions()...)
					if rem = pool.chain.GetBlock(rem.ParentHash(), rem.NumberU64()-1); rem == nil {
						logger.Error("Unrooted old chain seen by tx pool", "block", oldHead.Number, "hash", oldHead.Hash())
						return true
					}
					included = append(included, add.Transactions()...)
					if add = pool.chain.GetBlock(add.ParentHash(), add.NumberU64()-1); add == nil {
						logger.Error("Unrooted new chain seen by tx pool", "block", newHead.Number, "hash", newHead.Hash())
						return true
					}
				}
				reinject = types.TxDifference(discarded, included)
			}
		}
	}

	// Initialize the internal state to the current head
	if newHead == nil {
		newHead = pool.chain.CurrentBlock().Header() // Special case during testing
	}
	stateDB := newState
	if stateDB == nil {
		var err error
		stateDB, err = pool.chain.StateAt(newHead.Root)
		if err != nil {
			logger.Error("Failed to reset txpool state", "err", err)
			return false
		}
	}
	pool.currentState = stateDB
	pool.pendingNonce = make(map[common.Address]uint64)
	pool.currentBlockNumber = newHead.Number.Uint64()
	// The pool has left the block of its last pre-commit reset; the
	// pre-commit path sets it again.
	pool.preCommitHead = nil

	// Inject any transactions discarded due to reorgs
	logger.Debug("Reinjecting stale transactions", "count", len(reinject))
	senderCacher.recover(pool.signer, reinject)

	// pool.mu.Lock()
	// defer pool.mu.Unlock()

	pool.addTxsLocked(reinject, false)

	// validate the pool of pending transactions, this will remove
	// any transactions that have been included in the block or
	// have been invalidated because of another transaction (e.g.
	// higher gas price)
	pool.demoteUnexecutables()

	pool.txMu.Lock()
	// Update all accounts to the latest known pending nonce
	for addr, list := range pool.pending {
		txs := list.Flatten()
		if len(txs) > 0 {
			// Heavy but will be cached and is needed by the miner anyway
			pool.setPendingNonce(addr, txs[len(txs)-1].Nonce()+1)
		}
	}
	pool.txMu.Unlock()
	// Check the queue and move transactions over to the pending if possible
	// or remove those that have become invalid
	pool.promoteExecutables(nil)

	// Update all fork indicator by next pending block number.
	pool.rules = pool.chainconfig.Rules(new(big.Int).Add(newHead.Number, big.NewInt(1)))

	// It needs to update gas price of tx pool since magma hardfork
	if pool.rules.IsMagma {
		pset := pool.govModule.GetParamSet(newHead.Number.Uint64() + 1)
		pool.gasPrice = pset.ToKip71Config().NextMagmaBlockBaseFee(newHead.Number, newHead.BaseFee, newHead.GasUsed)
		if pool.rules.IsOsaka {
			pool.blobBaseFee = params.CalcBlobFee(pool.gasPrice)
		}
	}

	func() {
		pool.txMu.Lock()
		defer pool.txMu.Unlock()

		// pendingUnlocked() is supposed to be protected by pool.mu and pool.txMu.
		// - pool.mu is held by (1) callers of reset() - loop(), lockedReset() or (2) unnecessary - NewTxPool()
		// - pool.txMu is held here.
		queue, err := pool.queueUnlocked()
		if err != nil {
			logger.Error("Failed to get queue transactions, skip PostReset", "err", err)
			return
		}

		pending, err := pool.pendingUnlocked()
		if err != nil {
			logger.Error("Failed to get pending transactions, skip PostReset", "err", err)
			return
		}

		logger.Debug("Calling PostReset for each module", "len(pending)", len(pending))
		for _, module := range pool.modules {
			module.PostReset(oldHead, newHead, queue, pending)
		}
	}()
	return true
}

// Stop terminates the transaction pool.
func (pool *TxPool) Stop() {
	// Unsubscribe all subscriptions registered from txpool
	pool.scope.Close()

	// Unsubscribe subscriptions registered from blockchain
	pool.chainHeadSub.Unsubscribe()
	pool.chainPreCommitSub.Unsubscribe()
	pool.wg.Wait()

	if pool.journal != nil {
		pool.journal.close()
	}

	pool.StopSpamThrottler()
	logger.Info("Transaction pool stopped")
}

// SubscribeNewTxsEvent registers a subscription of NewTxsEvent and
// starts sending event to the given channel.
func (pool *TxPool) SubscribeNewTxsEvent(ch chan<- NewTxsEvent) event.Subscription {
	return pool.scope.Track(pool.txFeed.Subscribe(ch))
}

// GasPrice returns the current gas price enforced by the transaction pool.
func (pool *TxPool) GasPrice() *big.Int {
	pool.mu.RLock()
	defer pool.mu.RUnlock()

	return new(big.Int).Set(pool.gasPrice)
}

// SetGasPrice updates the gas price of the transaction pool for new transactions, and drops all old transactions.
func (pool *TxPool) SetGasPrice(price *big.Int) {
	if pool.rules.IsMagma {
		logger.Info("Ignoring SetGasPrice after Magma fork")
		return
	}
	if pool.gasPrice.Cmp(price) != 0 {
		pool.mu.Lock()

		logger.Info("TxPool.SetGasPrice", "before", pool.gasPrice, "after", price)

		pool.gasPrice = price
		pool.pending = make(map[common.Address]*txList)
		pool.queue = make(map[common.Address]*txList)
		pool.pendingCount = 0
		pool.queuedCount = 0
		pool.beats = make(map[common.Address]time.Time)
		pool.all = newTxLookup()
		pool.pendingNonce = make(map[common.Address]uint64)
		pool.locals = newAccountSet(pool.signer)
		pool.priced = newTxPricedList(pool.all)

		pool.mu.Unlock()
	}
}

// CurrentBlockNumber returns the head block number the pool last reset to.
func (pool *TxPool) CurrentBlockNumber() uint64 {
	pool.mu.RLock()
	defer pool.mu.RUnlock()

	return pool.currentBlockNumber
}

// Stats retrieves the current pool stats, namely the number of pending and the
// number of queued (non-executable) transactions.
func (pool *TxPool) Stats() (int, int) {
	pool.mu.RLock()
	defer pool.mu.RUnlock()

	return pool.stats()
}

// stats retrieves the current pool stats, namely the number of pending and the
// number of queued (non-executable) transactions.
func (pool *TxPool) stats() (int, int) {
	pending := 0
	for _, list := range pool.pending {
		pending += list.Len()
	}
	queued := 0
	for _, list := range pool.queue {
		queued += list.Len()
	}
	return pending, queued
}

// Content retrieves the data content of the transaction pool, returning all the
// pending as well as queued transactions, grouped by account and sorted by nonce.
func (pool *TxPool) Content() (map[common.Address]types.Transactions, map[common.Address]types.Transactions) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	pool.txMu.Lock()
	defer pool.txMu.Unlock()

	pending := make(map[common.Address]types.Transactions)
	for addr, list := range pool.pending {
		pending[addr] = list.Flatten()
	}
	queued := make(map[common.Address]types.Transactions)
	for addr, list := range pool.queue {
		queued[addr] = list.Flatten()
	}
	return pending, queued
}

// Pending retrieves all currently processable transactions, groupped by origin
// account and sorted by nonce. The returned transaction set is a copy and can be
// freely modified by calling code.
func (pool *TxPool) Pending() (map[common.Address]types.Transactions, error) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	pool.txMu.Lock()
	defer pool.txMu.Unlock()

	return pool.pendingUnlocked()
}

// pendingUnlocked must be protected by pool.mu AND pool.txMu by the caller.
func (pool *TxPool) pendingUnlocked() (map[common.Address]types.Transactions, error) {
	pending := make(map[common.Address]types.Transactions, len(pool.pending))
	for addr, list := range pool.pending {
		pending[addr] = list.Flatten()
	}
	return pending, nil
}

// queueUnlocked must be protected by pool.mu AND pool.txMu by the caller.
func (pool *TxPool) queueUnlocked() (map[common.Address]types.Transactions, error) {
	queue := make(map[common.Address]types.Transactions, len(pool.queue))
	for addr, list := range pool.queue {
		queue[addr] = list.Flatten()
	}
	return queue, nil
}

// CachedPendingTxsByCount retrieves about number of currently processable transactions
// by requested count, grouped by origin account and sorted by nonce.
func (pool *TxPool) CachedPendingTxsByCount(count int) types.Transactions {
	if count <= 0 {
		return nil
	}

	// It retrieves the half of the requested transaction recursively for returned
	// transactions much as possible.
	txPerAddr := count / 2
	if txPerAddr == 0 {
		txPerAddr = 1
	}

	pending := make(types.Transactions, 0, count)

	pool.mu.Lock()
	defer pool.mu.Unlock()
	pool.txMu.Lock()
	defer pool.txMu.Unlock()

	if len(pool.pending) == 0 {
		return nil
	}

	for _, list := range pool.pending {
		pendingPerAccount := list.CachedTxsFlattenByCount(txPerAddr)

		pending = append(pending, pendingPerAccount...)
		if len(pending) >= count {
			break
		}

		if len(pendingPerAccount) >= txPerAddr {
			if txPerAddr > 1 {
				txPerAddr = txPerAddr / 2
			}
		}
	}
	return pending
}

// local retrieves all currently known local transactions, groupped by origin
// account and sorted by nonce. The returned transaction set is a copy and can be
// freely modified by calling code.
func (pool *TxPool) local() map[common.Address]types.Transactions {
	txs := make(map[common.Address]types.Transactions)
	for addr := range pool.locals.accounts {
		if pending := pool.pending[addr]; pending != nil {
			txs[addr] = append(txs[addr], pending.Flatten()...)
		}
		if queued := pool.queue[addr]; queued != nil {
			txs[addr] = append(txs[addr], queued.Flatten()...)
		}
	}
	return txs
}

// validateTx checks whether a transaction is valid according to the consensus
// rules and adheres to some heuristic limits of the local node (price and size).
func (pool *TxPool) validateTx(tx *types.Transaction) error {
	if err := tx.ValidateSignatureListLength(); err != nil {
		return err
	}

	// Accept only legacy transactions until EIP-2718/2930 activates.
	if !pool.rules.IsEthTxType && tx.IsEthTypedTransaction() {
		return ErrTxTypeNotSupported
	}
	// Reject dynamic fee transactions until EIP-1559 activates.
	if !pool.rules.IsEthTxType && tx.Type() == types.TxTypeEthereumDynamicFee {
		return ErrTxTypeNotSupported
	}

	// Reject set code transactions until EIP-7600(prague) activates.
	if !pool.rules.IsPrague && tx.Type() == types.TxTypeEthereumSetCode {
		return ErrTxTypeNotSupported
	}

	// Reject blob transactions until EIP-7607(osaka) activates.
	if !pool.rules.IsOsaka && tx.Type() == types.TxTypeEthereumBlob {
		return ErrTxTypeNotSupported
	}

	// Check whether the init code size has been exceeded
	if pool.rules.IsShanghai && tx.To() == nil && len(tx.Data()) > params.MaxInitCodeSize {
		return fmt.Errorf("%w: code size %v, limit %v", ErrMaxInitCodeSizeExceeded, len(tx.Data()), params.MaxInitCodeSize)
	}

	// Sanity check for gas limit
	if tx.Gas() > params.UpperGasLimit {
		return fmt.Errorf("%w: gas %v, limit %v", ErrGasLimit, tx.Gas(), params.UpperGasLimit)
	}

	// Check chain Id first.
	if tx.Protected() && tx.ChainId().Cmp(pool.chainconfig.ChainID) != 0 {
		return ErrInvalidChainId
	}

	// NOTE-Kaia Drop transactions with unexpected gasPrice
	// If the transaction type is DynamicFee tx, Compare transaction's GasFeeCap(MaxFeePerGas) and GasTipCap with tx pool's gasPrice to check to have same value.
	if tx.Type() == types.TxTypeEthereumDynamicFee || tx.Type() == types.TxTypeEthereumSetCode {
		// Sanity check for extremely large numbers
		if tx.GasTipCap().BitLen() > 256 {
			return ErrTipVeryHigh
		}

		if tx.GasFeeCap().BitLen() > 256 {
			return ErrFeeCapVeryHigh
		}

		// Ensure gasFeeCap is greater than or equal to gasTipCap.
		if tx.GasFeeCap().Cmp(tx.GasTipCap()) < 0 {
			return ErrTipAboveFeeCap
		}

		if pool.rules.IsMagma {
			// Ensure transaction's gasFeeCap is greater than or equal to transaction pool's gasPrice(baseFee).
			if pool.gasPrice.Cmp(tx.GasFeeCap()) > 0 {
				logger.Trace("fail to validate maxFeePerGas", "pool.gasPrice", pool.gasPrice, "maxFeePerGas", tx.GasFeeCap())
				return ErrFeeCapBelowBaseFee
			}
		} else {

			if pool.gasPrice.Cmp(tx.GasTipCap()) != 0 {
				logger.Trace("fail to validate maxPriorityFeePerGas", "unitprice", pool.gasPrice, "maxPriorityFeePerGas", tx.GasFeeCap())
				return ErrInvalidGasTipCap
			}

			if pool.gasPrice.Cmp(tx.GasFeeCap()) != 0 {
				logger.Trace("fail to validate maxFeePerGas", "unitprice", pool.gasPrice, "maxFeePerGas", tx.GasTipCap())
				return ErrInvalidGasFeeCap
			}
		}

	} else {
		if pool.rules.IsMagma {
			if pool.gasPrice.Cmp(tx.GasPrice()) > 0 {
				// Ensure transaction's gasPrice is greater than or equal to transaction pool's gasPrice(baseFee).
				logger.Trace("fail to validate gasprice", "pool.gasPrice", pool.gasPrice, "tx.gasPrice", tx.GasPrice())
				return ErrGasPriceBelowBaseFee
			}
		} else {
			// Unitprice policy before magma hardfork
			if pool.gasPrice.Cmp(tx.GasPrice()) != 0 {
				logger.Trace("fail to validate unitprice", "unitPrice", pool.gasPrice, "txUnitPrice", tx.GasPrice())
				return ErrInvalidUnitPrice
			}
		}
	}

	// Reject transactions over MaxTxDataSize to prevent DOS attacks
	// Note: Sidecar are not included in the size calculation.
	// Sidecar-specific validation must be done elsewhere.
	if uint64(tx.SizeWithoutBlobTxSidecar()) > MaxTxDataSize {
		return ErrOversizedData
	}

	// Transactions can't be negative. This may never happen using RLP decoded
	// transactions but may occur if you create a transaction using the RPC.
	if tx.Value().Sign() < 0 {
		return ErrNegativeValue
	}

	// Make sure the transaction is signed properly
	gasFrom, err := tx.ValidateSender(pool.signer, pool.currentState, pool.currentBlockNumber)
	if err != nil {
		return types.ErrSender(err)
	}

	// Limit nonce to 2^64-1 per EIP-2681
	if tx.Nonce()+1 < tx.Nonce() {
		return ErrNonceMax
	}

	var (
		from          = tx.ValidatedSender()
		senderBalance = pool.getBalance(from)
		gasFeePayer   = uint64(0)
	)
	// Ensure the transaction adheres to nonce ordering
	if pool.getNonce(from) > tx.Nonce() {
		return ErrNonceTooLow
	}

	// If module recognizes the tx, run an alternative balance check and then skip the default balance check later.
	shouldSkipBalanceCheck := false
	for _, module := range pool.modules {
		if module.IsModuleTx(tx) {
			if checkBalance := module.GetCheckBalance(); checkBalance != nil {
				shouldSkipBalanceCheck = true
				err := checkBalance(tx)
				if err != nil {
					logger.Trace("[tx_pool] invalid funds of module transaction sender", "from", from, "txhash", tx.Hash().Hex())
					return err
				}
			}
			break
		}
	}

	// Transactor should have enough funds to cover the costs
	// cost == V + GP * GL
	if tx.IsFeeDelegatedTransaction() {
		// balance check for fee-delegated tx
		gasFeePayer, err = tx.ValidateFeePayer(pool.signer, pool.currentState, pool.currentBlockNumber)
		if err != nil {
			return types.ErrFeePayer(err)
		}

		var (
			feePayer            = tx.ValidatedFeePayer()
			feePayerBalance     = pool.getBalance(feePayer)
			feeRatio, isRatioTx = tx.FeeRatio()
		)
		if isRatioTx {
			// Check fee ratio range
			if !feeRatio.IsValid() {
				return kerrors.ErrFeeRatioOutOfRange
			}

			feeByFeePayer, feeBySender := types.CalcFeeWithRatio(feeRatio, tx.Fee())

			if senderBalance.Cmp(new(big.Int).Add(tx.Value(), feeBySender)) < 0 {
				logger.Trace("[tx_pool] insufficient funds for feeBySender", "from", from, "balance", senderBalance, "feeBySender", feeBySender)
				return ErrInsufficientFundsFrom
			}

			if feePayerBalance.Cmp(feeByFeePayer) < 0 {
				logger.Trace("[tx_pool] insufficient funds for feeByFeePayer", "feePayer", feePayer, "balance", feePayerBalance, "feeByFeePayer", feeByFeePayer)
				return ErrInsufficientFundsFeePayer
			}
		} else {
			if senderBalance.Cmp(tx.Value()) < 0 {
				logger.Trace("[tx_pool] insufficient funds for cost(value)", "from", from, "balance", senderBalance, "value", tx.Value())
				return ErrInsufficientFundsFrom
			}

			if feePayerBalance.Cmp(tx.Fee()) < 0 {
				logger.Trace("[tx_pool] insufficient funds for cost(gas * price)", "feePayer", feePayer, "balance", feePayerBalance, "fee", tx.Fee())
				return ErrInsufficientFundsFeePayer
			}
		}
		// additional balance check in case of sender = feepayer
		// since a single account has to bear the both cost(feepayer_cost + sender_cost),
		// it is necessary to check whether the balance is equal to the sum of the cost.
		if from == feePayer && senderBalance.Cmp(tx.Cost()) < 0 {
			logger.Trace("[tx_pool] insufficient funds for cost(gas * price + value)", "from", from, "balance", senderBalance, "cost", tx.Cost())
			return ErrInsufficientFundsFrom
		}
	} else if !shouldSkipBalanceCheck {
		// balance check for non-fee-delegated tx
		if senderBalance.Cmp(tx.Cost()) < 0 {
			logger.Trace("[tx_pool] insufficient funds for cost(gas * price + value)", "from", from, "balance", senderBalance, "cost", tx.Cost())
			return ErrInsufficientFundsFrom
		}
	}

	intrGas, err := tx.IntrinsicGas(pool.currentBlockNumber)
	sigValGas := gasFrom + gasFeePayer
	if err != nil {
		return err
	}
	if tx.Gas() < intrGas+sigValGas {
		return ErrIntrinsicGas
	}
	// Ensure the transaction can cover floor data gas.
	if pool.rules.IsPrague {
		floorDataGas, err := FloorDataGas(tx.Type(), tx.Data(), sigValGas)
		if err != nil {
			return err
		}
		if tx.Gas() < floorDataGas {
			return fmt.Errorf("%w: gas %v, minimum needed %v", ErrFloorDataGas, tx.Gas(), floorDataGas)
		}
	}

	if tx.Type() == types.TxTypeEthereumBlob {
		if err := pool.validateBlobTx(tx); err != nil {
			return err
		}
	}

	if tx.Type() == types.TxTypeEthereumSetCode {
		if len(tx.AuthList()) == 0 {
			return errors.New("set code tx must have at least one authorization tuple")
		}
	}

	if err := pool.validateAuth(tx); err != nil {
		return err
	}

	// "tx.Validate()" conducts additional validation for each new txType.
	// Validate humanReadable address when this tx has "true" in the humanReadable field.
	// Validate accountKey when the this create or update an account
	// Validate the existence of the address which will be created though this Tx
	// Validate a contract account whether it is executable
	if err := tx.Validate(pool.currentState, pool.signer, pool.currentBlockNumber, false); err != nil {
		return err
	}

	return nil
}

func (pool *TxPool) checkDelegationLimit(tx *types.Transaction) error {
	from, _ := types.Sender(pool.signer, tx) // validated

	// Short circuit if the sender has neither delegation nor pending delegation.
	if pool.currentState.GetCodeHash(from) == types.EmptyCodeHash && !pool.all.hasAuth(from) {
		return nil
	}
	pending := pool.pending[from]
	if pending == nil {
		// Transaction with gapped nonce is not supported for delegated accounts
		if pool.getPendingNonce(from) != tx.Nonce() {
			return ErrOutOfOrderTxFromDelegated
		}
		return nil
	}
	// Transaction replacement is supported
	if pending.Contains(tx.Nonce()) {
		return nil
	}
	return ErrInflightTxLimitReached
}

// validateBlobTx validates the blob transaction fields.
func (pool *TxPool) validateBlobTx(tx *types.Transaction) error {
	sidecar := tx.BlobTxSidecar()
	if sidecar == nil {
		return errors.New("missing sidecar in blob transaction")
	}
	// Ensure the blob fee cap satisfies the minimum blob gas price
	if tx.BlobGasFeeCapIntCmp(pool.blobBaseFee) < 0 {
		return fmt.Errorf("%w: blob fee cap %v, minimum needed %v", ErrTxGasPriceTooLow, tx.BlobGasFeeCap(), pool.blobBaseFee)
	}
	// Ensure the number of items in the blob transaction and various side
	// data match up before doing any expensive validations
	hashes := tx.BlobHashes()
	if len(hashes) == 0 {
		return errors.New("blobless blob transaction")
	}
	if len(hashes) > params.BlobTxMaxBlobs {
		return fmt.Errorf("too many blobs in transaction: have %d, permitted %d", len(hashes), params.BlobTxMaxBlobs)
	}
	if err := sidecar.ValidateWithBlobHashes(hashes); err != nil {
		return err
	}
	return nil
}

// validateAuth verifies that the transaction complies with code authorization
// restrictions brought by SetCode transaction type.
func (pool *TxPool) validateAuth(tx *types.Transaction) error {
	// Allow at most one in-flight tx for delegated accounts or those with a
	// pending authorization.
	if err := pool.checkDelegationLimit(tx); err != nil {
		return err
	}

	// For symmetry, allow at most one in-flight tx for any authority with a
	// pending transaction.
	for _, auth := range tx.SetCodeAuthorities() {
		var count int
		if pending := pool.pending[auth]; pending != nil {
			count += pending.Len()
		}
		if queue := pool.queue[auth]; queue != nil {
			count += queue.Len()
		}
		// Replace the existing in-flight transaction for delegated accounts
		// are still supported
		if count > 1 {
			return ErrAuthorityReserved
		}
	}
	return nil
}

// getMaxTxFromQueueWhenNonceIsMissing finds and returns a trasaction with max nonce in queue when a given Tx has missing nonce.
// Otherwise it returns a given Tx itself.
func (pool *TxPool) getMaxTxFromQueueWhenNonceIsMissing(tx *types.Transaction, from *common.Address) *types.Transaction {
	txs := pool.queue[*from].txs

	maxTx := tx
	if txs.Get(tx.Nonce()) != nil {
		return maxTx
	}

	for _, t := range txs.items {
		if maxTx.Nonce() < t.Nonce() {
			maxTx = t
		}
	}
	return maxTx
}

// add validates a transaction and inserts it into the non-executable queue for
// later pending promotion and execution. If the transaction is a replacement for
// an already pending or queued one, it overwrites the previous and returns this
// so outer code doesn't uselessly call promote.
//
// If a newly added transaction is marked as local, its sending account will be
// whitelisted, preventing any associated transaction from being dropped out of
// the pool due to pricing constraints.
func (pool *TxPool) add(tx *types.Transaction, local bool) (bool, error) {
	for _, module := range pool.modules {
		if module.IsModuleTx(tx) {
			err := module.PreAddTx(tx, local)
			if err != nil {
				return false, err
			}
			break
		}
	}

	// If the transaction is already known, discard it
	hash := tx.Hash()
	if pool.all.Get(hash) != nil {
		logger.Trace("Discarding already known transaction", "hash", hash)
		return false, fmt.Errorf("known transaction: %x", hash)
	}
	// If the transaction fails basic validation, discard it
	if err := pool.validateTx(tx); err != nil {
		logger.Trace("Discarding invalid transaction", "hash", hash, "err", err)
		invalidTxCounter.Inc(1)
		return false, err
	}

	// If the transaction pool is full and new Tx is valid,
	// (1) discard a new Tx if there is no room for the account of the Tx
	// (2) discard a new Tx if the new Tx does not have a missing nonce
	// (3) discard underpriced transactions
	// (4) remove an old Tx with the largest nonce from queue to make a room for a new Tx with missing nonce
	if uint64(pool.all.Slots()+numSlots(tx)) > pool.config.ExecSlotsAll+pool.config.NonExecSlotsAll {
		// (1) discard a new Tx if there is no room for the account of the Tx
		from, _ := types.Sender(pool.signer, tx)
		if pool.queue[from] == nil {
			logger.Trace("Rejecting a new Tx, because TxPool is full and there is no room for the account", "hash", tx.Hash(), "account", from)
			refusedTxCounter.Inc(1)
			return false, fmt.Errorf("txpool is full: %d", uint64(pool.all.Count()))
		}

		maxTx := pool.getMaxTxFromQueueWhenNonceIsMissing(tx, &from)
		if maxTx == tx {
			// (2) discard a new Tx if the new Tx does not have a missing nonce
			logger.Trace("Rejecting a new Tx, because TxPool is full and a new TX does not have missing nonce", "hash", tx.Hash())
			refusedTxCounter.Inc(1)
			return false, fmt.Errorf("txpool is full and the new tx does not have missing nonce: %d", uint64(pool.all.Count()))
		}

		// (3) discard underpriced transactions, before the eviction in (4): a refused
		// tx must leave the sender's queue untouched, so the eviction only runs once
		// the tx is certain to be admitted.
		if !local && pool.priced.Underpriced(tx, pool.locals) {
			logger.Trace("Discarding underpriced transaction", "hash", hash, "price", tx.GasPrice())
			underpricedTxCounter.Inc(1)
			return false, ErrUnderpriced
		}

		// (4) remove an old Tx with the largest nonce from queue to make a room for a new Tx with missing nonce
		pool.removeTx(maxTx.Hash(), true)
		logger.Trace("Removing an old Tx with the max nonce to insert a new Tx with missing nonce, because TxPool is full", "account", from, "new nonce(previously missing)", tx.Nonce(), "removed max nonce", maxTx.Nonce())

		// New transaction is better than our worse ones, make room for it.
		// Guarded: a multi-slot maxTx makes the count negative, which panics in Discard's make.
		if count := pool.all.Slots() - int(pool.config.ExecSlotsAll+pool.config.NonExecSlotsAll) + numSlots(tx); count > 0 {
			drop := pool.priced.Discard(count, pool.locals)
			for _, tx := range drop {
				logger.Trace("Discarding freshly underpriced transaction", "hash", tx.Hash(), "price", tx.GasPrice())
				underpricedTxCounter.Inc(1)
				pool.removeTx(tx.Hash(), false)
			}
		}
	}
	// If the transaction is replacing an already pending one, do directly
	from, _ := types.Sender(pool.signer, tx) // already validated
	if list := pool.pending[from]; list != nil && list.Overlaps(tx) {
		// Nonce already pending, check if required price bump is met
		inserted, old := list.Add(tx, pool.config.PriceBump, pool.rules.IsMagma)
		if !inserted {
			pendingDiscardCounter.Inc(1)
			return false, ErrAlreadyNonceExistInPool
		}
		// New transaction is better, replace old one
		if old != nil {
			pool.all.Remove(old.Hash())
			pool.priced.Removed()
			pendingReplaceCounter.Inc(1)
		}
		pool.all.Add(tx)
		pool.priced.Put(tx)
		pool.journalTx(from, tx)

		logger.Trace("Pooled new executable transaction", "hash", hash, "from", from, "to", tx.To())

		// We've directly injected a replacement transaction, notify subsystems
		pool.txFeedCh <- types.Transactions{tx}

		return old != nil, nil
	}
	// New transaction isn't replacing a pending one, push into queue
	replace, err := pool.enqueueTx(hash, tx)
	if err != nil {
		return false, err
	}
	// Mark local addresses and journal local transactions
	if local {
		pool.locals.add(from)
	}
	pool.journalTx(from, tx)

	logger.Trace("Pooled new future transaction", "hash", hash, "from", from, "to", tx.To())
	return replace, nil
}

// enqueueTx inserts a new transaction into the non-executable transaction queue.
//
// Note, this method assumes the pool lock is held!
func (pool *TxPool) enqueueTx(hash common.Hash, tx *types.Transaction) (bool, error) {
	// Try to insert the transaction into the future queue
	from, _ := types.Sender(pool.signer, tx) // already validated
	if pool.queue[from] == nil {
		pool.queue[from] = newTxList(false)
		// Refresh the beat on (re)creation so the account doesn't inherit a
		// stale one and become the next eviction victim.
		pool.beats[from] = time.Now()
	}
	inserted, old := pool.queue[from].Add(tx, pool.config.PriceBump, pool.rules.IsMagma)
	if !inserted {
		// An older transaction was better, discard this
		queuedDiscardCounter.Inc(1)
		return false, ErrAlreadyNonceExistInPool
	}
	// Discard any previous transaction and mark this
	if old != nil {
		pool.all.Remove(old.Hash())
		pool.priced.Removed()
		queuedReplaceCounter.Inc(1)
	} else {
		pool.queuedCount++
	}
	if pool.all.Get(hash) == nil {
		pool.all.Add(tx)
		pool.priced.Put(tx)
	}
	return old != nil, nil
}

// journalTx adds the specified transaction to the local disk journal if it is
// deemed to have been sent from a local account.
func (pool *TxPool) journalTx(from common.Address, tx *types.Transaction) {
	// Only journal if it's enabled and the transaction is local
	if pool.journal == nil || !pool.locals.contains(from) {
		return
	}
	for _, module := range pool.modules {
		if module.IsModuleTx(tx) {
			return
		}
	}
	if err := pool.journal.insert(tx); err != nil {
		logger.Error("Failed to journal local transaction", "err", err)
	}
}

// promoteTx adds a transaction to the pending (processable) list of transactions
// and returns whether it was inserted or an older was better.
//
// Note, this method assumes the pool lock is held!
func (pool *TxPool) promoteTx(addr common.Address, hash common.Hash, tx *types.Transaction) bool {
	// Try to insert the transaction into the pending queue
	if pool.pending[addr] == nil {
		pool.pending[addr] = newTxList(true)
	}
	list := pool.pending[addr]

	inserted, old := list.Add(tx, pool.config.PriceBump, pool.rules.IsMagma)
	if !inserted {
		// An older transaction was better, discard this
		pool.all.Remove(hash)
		pool.priced.Removed()

		pendingDiscardCounter.Inc(1)
		return false
	}
	// Otherwise discard any previous transaction and mark this
	if old != nil {
		pool.all.Remove(old.Hash())
		pool.priced.Removed()

		pendingReplaceCounter.Inc(1)
	} else {
		pool.pendingCount++
	}
	// Failsafe to work around direct pending inserts (tests)
	if pool.all.Get(hash) == nil {
		pool.all.Add(tx)
		pool.priced.Put(tx)
	}
	// Set the potentially new pending nonce and notify any subsystems of the new tx
	pool.beats[addr] = time.Now()
	pool.setPendingNonce(addr, tx.Nonce()+1)

	return true
}

// HandleTxMsg transfers transactions to a channel where handleTxMsg calls AddRemotes
// to handle them. This is made not to wait from the results from TxPool.AddRemotes.
func (pool *TxPool) HandleTxMsg(txs types.Transactions) {
	if pool.config.DenyRemoteTx {
		return
	}

	// Filter spam txs based on to-address of failed txs
	spamThrottler := GetSpamThrottler()
	if spamThrottler != nil {
		poolSize := uint64(pool.all.Count())

		// Activate spam throttler when pool has enough txs
		if poolSize > uint64(spamThrottler.config.ActivateTxPoolSize) {
			allowTxs, throttleTxs := spamThrottler.classifyTxs(txs)

			for _, tx := range throttleTxs {
				select {
				case spamThrottler.throttleCh <- tx:
				default:
					logger.Trace("drop a tx when throttleTxs channel is full", "txHash", tx.Hash())
					throttlerDropCount.Inc(1)
				}
			}

			txs = allowTxs
		}
	}

	pool.txMsgCh <- txs
}

func (pool *TxPool) throttleLoop(spamThrottler *throttler) {
	ticker := time.Tick(time.Second)
	throttleNum := int(spamThrottler.config.ThrottleTPS)

	for {
		select {
		case <-spamThrottler.quitCh:
			logger.Info("Stop spam throttler loop")
			return

		case <-ticker:
			txs := types.Transactions{}

			iterNum := min(len(spamThrottler.throttleCh), throttleNum)

			for range iterNum {
				tx := <-spamThrottler.throttleCh
				txs = append(txs, tx)
			}

			if len(txs) > 0 {
				pool.AddRemotes(txs)
			}
		}
	}
}

func (pool *TxPool) StartSpamThrottler(conf *ThrottlerConfig) error {
	spamThrottlerMu.Lock()
	defer spamThrottlerMu.Unlock()

	if spamThrottler != nil {
		return errors.New("spam throttler was already running")
	}

	if conf == nil {
		conf = DefaultSpamThrottlerConfig
	}

	if err := validateConfig(conf); err != nil {
		return err
	}

	t := &throttler{
		config:     conf,
		candidates: make(map[common.Address]int),
		throttled:  make(map[common.Address]int),
		allowed:    make(map[common.Address]bool),
		mu:         new(sync.RWMutex),
		threshold:  conf.InitialThreshold,
		throttleCh: make(chan *types.Transaction, conf.ThrottleTPS*5),
		quitCh:     make(chan struct{}),
	}

	go pool.throttleLoop(t)

	spamThrottler = t
	logger.Info("Start spam throttler", "config", *conf)
	return nil
}

func (pool *TxPool) StopSpamThrottler() {
	spamThrottlerMu.Lock()
	defer spamThrottlerMu.Unlock()

	if spamThrottler != nil {
		close(spamThrottler.quitCh)
	}

	spamThrottler = nil
	candidateSizeGauge.Update(0)
	throttledSizeGauge.Update(0)
	allowedSizeGauge.Update(0)
	throttlerUpdateTimeGauge.Update(0)
	throttlerDropCount.Clear()
}

// handleTxMsg calls TxPool.AddRemotes by retrieving transactions from TxPool.txMsgCh.
func (pool *TxPool) handleTxMsg() {
	defer pool.wg.Done()

	for {
		select {
		case txs := <-pool.txMsgCh:
			pool.AddRemotes(txs)
		case <-pool.chainHeadSub.Err():
			return
		}
	}
}

func (pool *TxPool) handleTxFeed() {
	defer pool.wg.Done()

	for {
		select {
		case txs := <-pool.txFeedCh:
			pool.txFeed.Send(NewTxsEvent{txs})
		case <-pool.chainHeadSub.Err():
			return
		}
	}
}

// AddLocal enqueues a single transaction into the pool if it is valid, marking
// the sender as a local one in the mean time, ensuring it goes around the local
// pricing constraints.
func (pool *TxPool) AddLocal(tx *types.Transaction) error {
	if tx.Type().IsChainDataAnchoring() && !pool.config.AllowLocalAnchorTx {
		return errNotAllowedAnchoringTx
	}

	if poolSize := uint64(pool.all.Count()); poolSize >= pool.config.ExecSlotsAll+pool.config.NonExecSlotsAll {
		return fmt.Errorf("txpool is full: %d", poolSize)
	}
	return pool.addTx(tx, !pool.config.NoLocals)
}

// AddRemote enqueues a single transaction into the pool if it is valid. If the
// sender is not among the locally tracked ones, full pricing constraints will
// apply.
func (pool *TxPool) AddRemote(tx *types.Transaction) error {
	return pool.addTx(tx, false)
}

// AddLocals enqueues a batch of transactions into the pool if they are valid,
// marking the senders as a local ones in the mean time, ensuring they go around
// the local pricing constraints.
func (pool *TxPool) AddLocals(txs []*types.Transaction) []error {
	return pool.checkAndAddTxs(txs, !pool.config.NoLocals)
}

// AddRemotes enqueues a batch of transactions into the pool if they are valid.
// If the senders are not among the locally tracked ones, full pricing constraints
// will apply.
func (pool *TxPool) AddRemotes(txs []*types.Transaction) []error {
	return pool.checkAndAddTxs(txs, false)
}

// checkAndAddTxs compares the size of given transactions and the capacity of TxPool.
// If given transactions exceed the capacity of TxPool, it slices the given transactions
// so it can fit into TxPool's capacity.
func (pool *TxPool) checkAndAddTxs(txs []*types.Transaction, local bool) []error {
	// Single-tx fast path: bypass the slot pre-check so add()'s existing
	// missing-nonce admission can run even when the pool is at cap.
	if len(txs) == 1 {
		return []error{pool.addTx(txs[0], local)}
	}

	poolSize := uint64(pool.all.Count())
	poolCapacity := int(pool.config.ExecSlotsAll + pool.config.NonExecSlotsAll - poolSize)
	numTxs := len(txs)

	if poolCapacity < numTxs {
		txs = txs[:poolCapacity]
	}

	errs := pool.addTxs(txs, local)

	if poolCapacity < numTxs {
		for i := 0; i < numTxs-poolCapacity; i++ {
			errs = append(errs, ErrTxPoolOverflow)
		}
	}

	return errs
}

// addTx enqueues a single transaction into the pool if it is valid.
func (pool *TxPool) addTx(tx *types.Transaction, local bool) error {
	// RPC latency path: recover sender synchronously, skipping the async queue.
	// Keep the ingress bound: never ecrecover an oversized signature list.
	if !pool.warmFromKnownTx(tx) && tx.ValidateSignatureListLength() == nil {
		cacheSender(pool.signer, tx)
	}

	pool.mu.Lock()
	defer pool.mu.Unlock()

	// Try to inject the transaction and update any state
	replace, err := pool.add(tx, local)
	if err != nil {
		return err
	}
	// If we added a new transaction, run promotion checks and return
	if !replace {
		from, _ := types.Sender(pool.signer, tx) // already validated
		pool.promoteExecutables([]common.Address{from})
	}
	return nil
}

// addTxs attempts to queue a batch of transactions if they are valid.
func (pool *TxPool) addTxs(txs []*types.Transaction, local bool) []error {
	toRecover := make([]*types.Transaction, 0, len(txs))
	for _, tx := range txs {
		if !pool.warmFromKnownTx(tx) {
			toRecover = append(toRecover, tx)
		}
	}
	pool.recoverSenders(toRecover)

	pool.mu.Lock()
	defer pool.mu.Unlock()

	return pool.addTxsLocked(txs, local)
}

// recoverSenders avoids ecrecover work for transactions that exceed the
// signature-list limit accepted by the transaction pool. Block processing uses
// senderCacher directly so historical transactions remain replayable.
func (pool *TxPool) recoverSenders(txs []*types.Transaction) {
	validTxs := make([]*types.Transaction, 0, len(txs))
	for _, tx := range txs {
		if tx.ValidateSignatureListLength() == nil {
			validTxs = append(validTxs, tx)
		}
	}
	senderCacher.recover(pool.signer, validTxs)
}

func (pool *TxPool) warmFromKnownTx(tx *types.Transaction) bool {
	known := pool.Get(tx.Hash())
	if known == nil {
		return false
	}
	tx.CopySenderFrom(known)
	return true
}

// addTxsLocked attempts to queue a batch of transactions if they are valid,
// whilst assuming the transaction pool lock is already held.
func (pool *TxPool) addTxsLocked(txs []*types.Transaction, local bool) []error {
	// Add the batch of transaction, tracking the accepted ones
	dirty := make(map[common.Address]struct{})
	errs := make([]error, len(txs))

	for i, tx := range txs {
		var replace bool
		if replace, errs[i] = pool.add(tx, local); errs[i] == nil {
			if !replace {
				from, _ := types.Sender(pool.signer, tx) // already validated
				dirty[from] = struct{}{}
			}
		}
	}

	// Only reprocess the internal state if something was actually added
	if len(dirty) > 0 {
		addrs := make([]common.Address, 0, len(dirty))
		for addr := range dirty {
			addrs = append(addrs, addr)
		}
		pool.promoteExecutables(addrs)
	}
	return errs
}

// Status returns the status (unknown/pending/queued) of a batch of transactions
// identified by their hashes.
func (pool *TxPool) Status(hashes []common.Hash) []TxStatus {
	pool.mu.RLock()
	defer pool.mu.RUnlock()

	status := make([]TxStatus, len(hashes))
	for i, hash := range hashes {
		if tx := pool.all.Get(hash); tx != nil {
			from, _ := types.Sender(pool.signer, tx) // already validated
			if pool.pending[from] != nil && pool.pending[from].txs.items[tx.Nonce()] != nil {
				status[i] = TxStatusPending
			} else {
				status[i] = TxStatusQueued
			}
		}
	}
	return status
}

// Get returns a transaction if it is contained in the pool
// and nil otherwise.
func (pool *TxPool) Get(hash common.Hash) *types.Transaction {
	return pool.all.Get(hash)
}

// GetBlobSidecarFromStorage retrieves a blob sidecar from blob storage by block number and transaction index.
func (pool *TxPool) GetBlobSidecarFromStorage(blockNum *big.Int, txIndex int) (*types.BlobTxSidecar, error) {
	if pool.blobStorage == nil {
		return nil, errors.New("blob storage not initialized")
	}
	return pool.blobStorage.Get(blockNum, txIndex)
}

// GetBlobSidecarFromPool retrieves a blob sidecar from txpool by transaction hash.
func (pool *TxPool) GetBlobSidecarFromPool(txHash common.Hash) (*types.BlobTxSidecar, error) {
	pool.mu.RLock()
	defer pool.mu.RUnlock()

	tx := pool.all.Get(txHash)
	if tx == nil {
		return nil, fmt.Errorf("transaction not found in pool: %s", txHash.String())
	}
	if tx.Type() != types.TxTypeEthereumBlob {
		return nil, fmt.Errorf("transaction is not a blob transaction: %s", txHash.String())
	}
	sidecar := tx.BlobTxSidecar()
	if sidecar == nil {
		return nil, fmt.Errorf("blob sidecar not found for transaction: %s", txHash.String())
	}
	return sidecar, nil
}

// removeTx removes a single transaction from the queue, moving all subsequent
// transactions back to the future queue.
func (pool *TxPool) removeTx(hash common.Hash, outofbound bool) {
	// Fetch the transaction we wish to delete
	tx := pool.all.Get(hash)
	if tx == nil {
		return
	}
	addr, _ := types.Sender(pool.signer, tx) // already validated during insertion

	// Remove it from the list of known transactions
	pool.all.Remove(hash)
	if outofbound {
		pool.priced.Removed()
	}
	// Remove the transaction from the pending lists and reset the account nonce
	if pending := pool.pending[addr]; pending != nil {
		if removed, invalids := pending.Remove(tx); removed {
			// strict-mode Remove also strips invalidated higher-nonce txs from pending.
			pool.pendingCount -= uint64(1 + len(invalids))
			// If no more pending transactions are left, remove the list
			if pending.Empty() {
				delete(pool.pending, addr)
			}
			// Postpone any invalidated transactions (re-enqueue bumps queuedCount).
			for _, tx := range invalids {
				pool.enqueueTx(tx.Hash(), tx)
			}
			pool.updatePendingNonce(addr, tx.Nonce())
			return
		}
	}
	// Transaction is in the future queue
	if future := pool.queue[addr]; future != nil {
		if removed, _ := future.Remove(tx); removed {
			pool.queuedCount--
		}
		if future.Empty() {
			delete(pool.queue, addr)
		}
	}
}

// promoteExecutables moves transactions that have become processable from the
// future queue to the set of pending transactions. During this process, all
// invalidated transactions (low nonce, low balance) are deleted.
func (pool *TxPool) promoteExecutables(accounts []common.Address) {
	pool.txMu.Lock()
	defer pool.txMu.Unlock()
	// Track the promoted transactions to broadcast them at once
	var promoted []*types.Transaction

	// Gather all the accounts potentially needing updates
	if accounts == nil {
		accounts = make([]common.Address, 0, len(pool.queue))
		for addr := range pool.queue {
			accounts = append(accounts, addr)
		}
	}

	// Iterate over all accounts and promote any executable transactions
	for _, addr := range accounts {
		list := pool.queue[addr]
		if list == nil {
			continue // Just in case someone calls with a non existing account
		}
		// Drop all transactions that are deemed too old (low nonce)
		forwarded := list.Forward(pool.getNonce(addr))
		pool.queuedCount -= uint64(len(forwarded))
		for _, tx := range forwarded {
			hash := tx.Hash()
			logger.Trace("Removed old queued transaction", "hash", hash)
			pool.all.Remove(hash)
			pool.priced.Removed()
		}
		// Drop all transactions that are too costly (low balance). Queue is non-strict
		// so the second return value is always empty.
		drops, _ := list.Filter(addr, pool)
		pool.queuedCount -= uint64(len(drops))
		for _, tx := range drops {
			hash := tx.Hash()
			logger.Trace("Removed unpayable queued transaction", "hash", hash)
			pool.all.Remove(hash)
			pool.priced.Removed()
			queuedNofundsCounter.Inc(1)
		}

		// Gather all executable transactions and promote them. Ready / ReadyWithGasPrice
		// already removed them from the queue list.
		var readyTxs types.Transactions
		if pool.rules.IsMagma {
			readyTxs = list.ReadyWithGasPrice(pool.getPendingNonce(addr), pool.gasPrice, pool.modules)
		} else {
			readyTxs = list.Ready(pool.getPendingNonce(addr))
		}
		pool.queuedCount -= uint64(len(readyTxs))
		for _, tx := range readyTxs {
			hash := tx.Hash()
			if pool.promoteTx(addr, hash, tx) {
				logger.Trace("Promoting queued transaction", "hash", hash)
				promoted = append(promoted, tx)
			}
		}

		// Drop all transactions over the allowed limit
		if !pool.locals.contains(addr) {
			capped := list.Cap(int(pool.config.NonExecSlotsAccount))
			pool.queuedCount -= uint64(len(capped))
			for _, tx := range capped {
				hash := tx.Hash()
				pool.all.Remove(hash)
				pool.priced.Removed()
				queuedRateLimitCounter.Inc(1)
				logger.Trace("Removed cap-exceeding queued transaction", "hash", hash)
			}
		}
		// Delete the entire queue entry if it became empty.
		if list.Empty() {
			delete(pool.queue, addr)
		}
	}
	// Notify subsystem for new promoted transactions.
	if len(promoted) > 0 {
		pool.txFeedCh <- promoted
	}
	// If the pending limit is overflown, start equalizing allowances. The running
	// total is maintained incrementally so this is O(1) instead of O(N_senders).
	pending := pool.pendingCount

	if pending > pool.config.ExecSlotsAll {
		pendingBeforeCap := pending
		// Assemble a spam order to penalize large transactors first
		spammers := prque.New()
		for addr, list := range pool.pending {
			// Only evict transactions from high rollers
			if !pool.locals.contains(addr) && uint64(list.Len()) > pool.config.ExecSlotsAccount {
				spammers.Push(addr, int64(list.Len()))
			}
		}
		// Gradually drop transactions from offenders
		offenders := []common.Address{}
		for pending > pool.config.ExecSlotsAll && !spammers.Empty() {
			// Retrieve the next offender if not local address
			offender, _ := spammers.Pop()
			offenders = append(offenders, offender.(common.Address))

			// Equalize balances until all the same or below threshold
			if len(offenders) > 1 {
				// Calculate the equalization threshold for all current offenders
				threshold := pool.pending[offender.(common.Address)].Len()

				// Iteratively reduce all offenders until below limit or threshold reached
				for pending > pool.config.ExecSlotsAll && pool.pending[offenders[len(offenders)-2]].Len() > threshold {
					for i := 0; i < len(offenders)-1; i++ {
						list := pool.pending[offenders[i]]
						capped := list.Cap(list.Len() - 1)
						pool.pendingCount -= uint64(len(capped))
						for _, tx := range capped {
							// Drop the transaction from the global pools too
							hash := tx.Hash()
							pool.all.Remove(hash)
							pool.priced.Removed()

							// Update the account nonce to the dropped transaction
							pool.updatePendingNonce(offenders[i], tx.Nonce())
							logger.Trace("Removed fairness-exceeding pending transaction", "hash", hash)
						}
						pending--
					}
				}
			}
		}
		// If still above threshold, reduce to limit or min allowance
		if pending > pool.config.ExecSlotsAll && len(offenders) > 0 {
			for pending > pool.config.ExecSlotsAll && uint64(pool.pending[offenders[len(offenders)-1]].Len()) > pool.config.ExecSlotsAccount {
				for _, addr := range offenders {
					list := pool.pending[addr]
					capped := list.Cap(list.Len() - 1)
					pool.pendingCount -= uint64(len(capped))
					for _, tx := range capped {
						// Drop the transaction from the global pools too
						hash := tx.Hash()
						pool.all.Remove(hash)
						pool.priced.Removed()

						// Update the account nonce to the dropped transaction
						pool.updatePendingNonce(addr, tx.Nonce())
						logger.Trace("Removed fairness-exceeding pending transaction", "hash", hash)
					}
					pending--
				}
			}
		}
		pendingRateLimitCounter.Inc(int64(pendingBeforeCap - pending))
	}
	// If we've queued more transactions than the hard limit, drop oldest ones.
	// Read the incrementally maintained running total instead of summing every list.
	queued := pool.queuedCount

	if queued > pool.config.NonExecSlotsAll {
		// Sort by heartbeat with the stalest account last: the eviction loop below
		// pops from the tail, so the least-recently-active accounts are dropped first.
		addresses := make(addresssByHeartbeat, 0, len(pool.queue))
		for addr := range pool.queue {
			if !pool.locals.contains(addr) { // don't drop locals
				addresses = append(addresses, addressByHeartbeat{addr, pool.beats[addr]})
			}
		}
		sort.Sort(sort.Reverse(addresses))

		// Drop highest-nonce txs from the stalest accounts, keeping each
		// account's lowest queued tx so missing-nonce admission can heal it.
		for drop := queued - pool.config.NonExecSlotsAll; drop > 0 && len(addresses) > 0; {
			addr := addresses[len(addresses)-1]
			list := pool.queue[addr.address]

			addresses = addresses[:len(addresses)-1]

			txs := list.Flatten()
			for i := len(txs) - 1; i >= 1 && drop > 0; i-- {
				pool.removeTx(txs[i].Hash(), true)
				drop--
				queueCapEvictionCounter.Inc(1)
			}
		}
	}
}

// demoteUnexecutables removes invalid and processed transactions from the pools
// executable/pending queue and any subsequent transactions that become unexecutable
// are moved back into the future queue.
func (pool *TxPool) demoteUnexecutables() {
	pool.txMu.Lock()
	defer pool.txMu.Unlock()

	// full-validation count. demoteUnexecutables does full-validation for a limited number of txs.
	cnt := 0
	// Iterate over all accounts and demote any non-executable transactions
	for addr, list := range pool.pending {
		nonce := pool.getNonce(addr)
		var drops, invalids types.Transactions

		// Drop all transactions that are deemed too old (low nonce)
		forwarded := list.Forward(nonce)
		pool.pendingCount -= uint64(len(forwarded))
		for _, tx := range forwarded {
			hash := tx.Hash()
			logger.Trace("Removed old pending transaction", "hash", hash)
			pool.all.Remove(hash)
			pool.priced.Removed()
		}

		// demoteUnexecutables does full-validation for a limited number of txs. Otherwise, it only validate nonce.
		// The logic below loosely checks the tx count for the efficiency and the simplicity.
		if cnt < demoteUnexecutablesFullValidationTxLimit {
			cnt += list.Len()
			drops, invalids = list.Filter(addr, pool)
		} else {
			drops, invalids = list.FilterUnexecutable()
		}
		// Filter / FilterUnexecutable strip both drops and invalids from the pending
		// list. Invalids are re-enqueued to the queue below (queuedCount bumps via enqueueTx).
		pool.pendingCount -= uint64(len(drops) + len(invalids))

		// Drop all transactions that are unexecutable, and queue any invalids back for later
		for _, tx := range drops {
			hash := tx.Hash()
			logger.Trace("Removed unexecutable pending transaction", "hash", hash)
			pool.all.Remove(hash)
			pool.priced.Removed()
			pendingNofundsCounter.Inc(1)
		}

		for _, tx := range invalids {
			hash := tx.Hash()
			logger.Trace("Demoting pending transaction", "hash", hash)
			pool.enqueueTx(hash, tx)
		}
		// If there's a gap in front, warn (should never happen) and postpone all transactions
		if list.Len() > 0 && list.txs.Get(nonce) == nil {
			capped := list.Cap(0)
			pool.pendingCount -= uint64(len(capped))
			for _, tx := range capped {
				hash := tx.Hash()
				logger.Error("Demoting invalidated transaction", "hash", hash)
				pool.enqueueTx(hash, tx)
			}
		}

		// Enqueue transaction if gasPrice of transaction is lower than gasPrice of txPool.
		// All transactions with a nonce greater than enqueued transaction also stored queue.
		if pool.rules.IsMagma && list.Len() > 0 {
			for _, tx := range list.Flatten() {
				hash := tx.Hash()
				if tx.GasPrice().Cmp(pool.gasPrice) < 0 {
					logger.Trace("Demoting the tx that is lower than the baseFee and those greater than the nonce of the tx.", "txhash", hash)
					removed, invalids := list.Remove(tx) // delete all transactions satisfying the nonce value > tx.Nonce()
					if removed {
						// Both `tx` and `invalids` were stripped from pending; the re-enqueue
						// below bumps queuedCount per tx via enqueueTx.
						pool.pendingCount -= uint64(1 + len(invalids))
						for _, invalidTx := range invalids {
							pool.enqueueTx(invalidTx.Hash(), invalidTx)
						}
						pool.enqueueTx(hash, tx)
					}
					break
				}
			}
		}

		// Delete the entire queue entry if it became empty.
		if list.Empty() {
			delete(pool.pending, addr)
		}
	}
}

// getNonce returns the nonce of the account from the cache. If it is not in the cache, it gets the nonce from the stateDB.
func (pool *TxPool) getNonce(addr common.Address) uint64 {
	return pool.currentState.GetNonce(addr)
}

// getBalance returns the balance of the account from the cache. If it is not in the cache, it gets the balance from the stateDB.
func (pool *TxPool) getBalance(addr common.Address) *big.Int {
	return pool.currentState.GetBalance(addr)
}

// GetPendingNonce is a method to check the last nonce value of pending in external API.
// Use getPendingNonce to get the nonce value inside txpool because it catches the lock.
func (pool *TxPool) GetPendingNonce(addr common.Address) uint64 {
	pool.mu.Lock()
	defer pool.mu.Unlock()

	return pool.getPendingNonce(addr)
}

// getPendingNonce returns the canonical nonce for the managed or unmanaged account.
func (pool *TxPool) getPendingNonce(addr common.Address) uint64 {
	cNonce := pool.getNonce(addr)
	if pNonce, exist := pool.pendingNonce[addr]; !exist || pNonce < cNonce {
		pool.pendingNonce[addr] = cNonce
	}

	return pool.pendingNonce[addr]
}

// setPendingNonce sets the new canonical nonce for the managed state.
func (pool *TxPool) setPendingNonce(addr common.Address, nonce uint64) {
	pool.pendingNonce[addr] = nonce
}

// updatePendingNonce updates the account nonce to the dropped transaction.
func (pool *TxPool) updatePendingNonce(addr common.Address, nonce uint64) {
	if pool.getPendingNonce(addr) > nonce {
		pool.setPendingNonce(addr, nonce)
	}
}

func (pool *TxPool) RegisterTxPoolModule(modules ...kaiax.TxPoolModule) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	pool.modules = modules
}

func (pool *TxPool) sendMissingBlobSidecar(sidecar *MissingBlobSidecar) {
	select {
	case pool.missingBlobSidecarsCh <- sidecar:
	default:
		logger.Error("Missing blob sidecars channel is full, dropping notification", "txHash", sidecar.TxHash)
	}
}

func (pool *TxPool) SubscribeMissingBlobSidecars() <-chan *MissingBlobSidecar {
	return pool.missingBlobSidecarsCh
}

func (pool *TxPool) SaveBlobSidecar(txHash common.Hash, sidecar *types.BlobTxSidecar) error {
	if pool.blobStorage == nil {
		return errors.New("blob storage not initialized")
	}
	if sidecar == nil {
		return errors.New("sidecar is nil")
	}
	tx, _, blockNumber, txIndex := pool.chain.GetTxAndLookupInfo(txHash)
	if tx == nil {
		return errors.New("tx not found")
	}
	if tx.Type() != types.TxTypeEthereumBlob {
		return errors.New("tx is not a blob transaction")
	}
	if err := sidecar.ValidateWithBlobHashes(tx.BlobHashes()); err != nil {
		return err
	}
	return pool.blobStorage.Save(new(big.Int).SetUint64(blockNumber), int(txIndex), sidecar)
}

// saveAndPruneBlobStorage saves and prunes blob storage.
func (pool *TxPool) saveAndPruneBlobStorage(newHead *types.Block) {
	if pool.blobStorage == nil || newHead == nil {
		return
	}

	// skip if the block is too old
	if time.Since(time.Unix(int64(newHead.Time().Uint64()), 0)) > pool.config.BlobStorageConfig.Retention {
		logger.Debug("skipping blob storage save and prune because the block is too old", "blockNumber", newHead.Number(), "blockTime", newHead.Time(), "retention", pool.config.BlobStorageConfig.Retention)
		return
	}

	// prune blob storage at BLOCKS_PER_BUCKET block interval
	if new(big.Int).Mod(newHead.Number(), big.NewInt(int64(BLOCKS_PER_BUCKET))).Cmp(big.NewInt(0)) == 0 {
		go func() {
			if err := pool.blobStorage.Prune(newHead.Number()); err != nil {
				logger.Warn("failed to prune blob storage", "err", err)
			}
		}()
	}

	// save blob sidecars
	for i, tx := range newHead.Transactions() {
		if tx.Type() != types.TxTypeEthereumBlob {
			continue
		}

		// persist an inline sidecar only if it matches the tx's blob hashes;
		// otherwise fall through to the pool / validated fetch path
		if sidecar := tx.BlobTxSidecar(); sidecar != nil {
			if err := sidecar.ValidateWithBlobHashes(tx.BlobHashes()); err != nil {
				logger.Warn("discarding invalid inline blob sidecar", "blockNumber", newHead.Number(), "txIndex", i, "txHash", tx.Hash(), "err", err)
			} else {
				logger.Debug("saving blob sidecar from tx in finalized block", "blockNumber", newHead.Number(), "txIndex", i, "txHash", tx.Hash())
				go func() {
					if err := pool.blobStorage.Save(newHead.Number(), i, sidecar); err != nil {
						logger.Warn("failed to save blob sidecar", "err", err)
					}
				}()
				continue
			}
		}

		// try to get blob sidecar from local
		if sidecar, err := pool.GetBlobSidecarFromPool(tx.Hash()); sidecar != nil {
			logger.Debug("saving blob sidecar from pool", "blockNumber", newHead.Number(), "txIndex", i, "txHash", tx.Hash())
			go func() {
				if err := pool.blobStorage.Save(newHead.Number(), i, sidecar); err != nil {
					logger.Warn("failed to save blob sidecar", "err", err)
				}
			}()
			continue
		} else if err != nil {
			logger.Debug("failed to get blob sidecar from pool", "hash", tx.Hash(), "err", err)
		}

		// missing blob sidecar is sent to protocol manager to fetch later
		logger.Debug("missing blob sidecar is sent to protocol manager to fetch later", "blockNumber", newHead.Number(), "txIndex", i, "txHash", tx.Hash())
		pool.sendMissingBlobSidecar(&MissingBlobSidecar{
			BlockNum: newHead.Number(),
			TxIndex:  i,
			TxHash:   tx.Hash(),
		})
	}
}

// addressByHeartbeat is an account address tagged with its last activity timestamp.
type addressByHeartbeat struct {
	address   common.Address
	heartbeat time.Time
}

type addresssByHeartbeat []addressByHeartbeat

func (a addresssByHeartbeat) Len() int           { return len(a) }
func (a addresssByHeartbeat) Less(i, j int) bool { return a[i].heartbeat.Before(a[j].heartbeat) }
func (a addresssByHeartbeat) Swap(i, j int)      { a[i], a[j] = a[j], a[i] }

// accountSet is simply a set of addresses to check for existence, and a signer
// capable of deriving addresses from transactions.
type accountSet struct {
	accounts map[common.Address]struct{}
	signer   types.Signer
}

// newAccountSet creates a new address set with an associated signer for sender
// derivations.
func newAccountSet(signer types.Signer) *accountSet {
	return &accountSet{
		accounts: make(map[common.Address]struct{}),
		signer:   signer,
	}
}

// contains checks if a given address is contained within the set.
func (as *accountSet) contains(addr common.Address) bool {
	_, exist := as.accounts[addr]
	return exist
}

// containsTx checks if the sender of a given tx is within the set. If the sender
// cannot be derived, this method returns false.
func (as *accountSet) containsTx(tx *types.Transaction) bool {
	if addr, err := types.Sender(as.signer, tx); err == nil {
		return as.contains(addr)
	}
	return false
}

// add inserts a new address into the set to track.
func (as *accountSet) add(addr common.Address) {
	as.accounts[addr] = struct{}{}
}

// txLookup is used internally by TxPool to track transactions while allowing lookup without
// mutex contention.
//
// Note, although this type is properly protected against concurrent access, it
// is **not** a type that should ever be mutated or even exposed outside of the
// transaction pool, since its internal state is tightly coupled with the pools
// internal mechanisms. The sole purpose of the type is to permit out-of-bound
// peeking into the pool in TxPool.Get without having to acquire the widely scoped
// TxPool.mu mutex.
type txLookup struct {
	slots int
	blobs int // number of blob transactions in txs
	lock  sync.RWMutex
	txs   map[common.Hash]*types.Transaction

	auths map[common.Address][]common.Hash // All accounts with a pooled authorization
}

// newTxLookup returns a new txLookup structure.
func newTxLookup() *txLookup {
	slotsGauge.Update(int64(0))
	return &txLookup{
		txs:   make(map[common.Hash]*types.Transaction),
		auths: make(map[common.Address][]common.Hash),
	}
}

// Slots returns the current number of slots used in the lookup.
func (t *txLookup) Slots() int {
	t.lock.RLock()
	defer t.lock.RUnlock()

	return t.slots
}

// Range calls f on each key and value present in the map.
func (t *txLookup) Range(f func(hash common.Hash, tx *types.Transaction) bool) {
	t.lock.RLock()
	defer t.lock.RUnlock()

	for key, value := range t.txs {
		if !f(key, value) {
			break
		}
	}
}

// Get returns a transaction if it exists in the lookup, or nil if not found.
func (t *txLookup) Get(hash common.Hash) *types.Transaction {
	t.lock.RLock()
	defer t.lock.RUnlock()

	return t.txs[hash]
}

// Count returns the current number of items in the lookup.
func (t *txLookup) Count() int {
	t.lock.RLock()
	defer t.lock.RUnlock()

	return len(t.txs)
}

// Add adds a transaction to the lookup.
func (t *txLookup) Add(tx *types.Transaction) {
	t.lock.Lock()
	defer t.lock.Unlock()

	t.slots += numSlots(tx)
	slotsGauge.Update(int64(t.slots))

	if _, known := t.txs[tx.Hash()]; !known && tx.Type() == types.TxTypeEthereumBlob {
		t.blobs++
	}
	t.txs[tx.Hash()] = tx
	t.addAuthorities(tx)
}

// Remove removes a transaction from the lookup.
func (t *txLookup) Remove(hash common.Hash) {
	t.lock.Lock()
	defer t.lock.Unlock()

	tx, ok := t.txs[hash]
	if !ok {
		logger.Error("No transaction found to be deleted", "hash", hash)
		return
	}

	t.removeAuthorities(tx)
	t.slots -= numSlots(tx)
	slotsGauge.Update(int64(t.slots))

	if tx.Type() == types.TxTypeEthereumBlob {
		t.blobs--
	}
	delete(t.txs, hash)
}

// BlobCount returns the number of blob transactions in the lookup. Add and
// Remove are the only places that change txs, and they keep the count.
func (t *txLookup) BlobCount() int {
	t.lock.RLock()
	defer t.lock.RUnlock()

	return t.blobs
}

// addAuthorities tracks the supplied tx in relation to each authority it
// specifies.
func (t *txLookup) addAuthorities(tx *types.Transaction) {
	for _, addr := range tx.SetCodeAuthorities() {
		list, ok := t.auths[addr]
		if !ok {
			list = []common.Hash{}
		}
		if slices.Contains(list, tx.Hash()) {
			// Don't add duplicates.
			continue
		}
		t.auths[addr] = append(list, tx.Hash())
	}
}

// removeAuthorities stops tracking the supplied tx in relation to its
// authorities.
func (t *txLookup) removeAuthorities(tx *types.Transaction) {
	hash := tx.Hash()
	for _, addr := range tx.SetCodeAuthorities() {
		list := t.auths[addr]
		// Remove tx from tracker.
		if i := slices.Index(list, hash); i >= 0 {
			list = append(list[:i], list[i+1:]...)
		} else {
			logger.Error("Authority with untracked tx", "addr", addr, "hash", hash)
		}
		if len(list) == 0 {
			// If list is newly empty, delete it entirely.
			delete(t.auths, addr)
			continue
		}
		t.auths[addr] = list
	}
}

// hasAuth returns a flag indicating whether there are pending authorizations
// from the specified address.
func (t *txLookup) hasAuth(addr common.Address) bool {
	t.lock.RLock()
	defer t.lock.RUnlock()

	return len(t.auths[addr]) > 0
}

// numSlots calculates the number of slots needed for a single transaction.
func numSlots(tx *types.Transaction) int {
	return int((tx.Size() + txSlotSize - 1) / txSlotSize)
}

// Clear implements removing all tracked txs from the pool
func (pool *TxPool) Clear() {
	pool.mu.Lock()
	defer pool.mu.Unlock()

	pool.all = newTxLookup()
	pool.priced = newTxPricedList(pool.all)
	pool.pending = make(map[common.Address]*txList)
	pool.queue = make(map[common.Address]*txList)
	pool.pendingCount = 0
	pool.queuedCount = 0
	pool.pendingNonce = make(map[common.Address]uint64)
}
