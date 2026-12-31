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

// Package kaiabft implements a BFT consensus engine with speculative execution.
//
// Validators other than the proposer execute the proposal in the background
// and put the result in a cache. InsertChain uses it to skip re-execution.
//
// Its rules are those of istanbul/core, including the recovery with prepared
// certificates in rounds above zero after the Permissionless fork (recovery.go).
package kaiabft

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	lru "github.com/hashicorp/golang-lru"
	"github.com/kaiachain/kaia/blockchain"
	"github.com/kaiachain/kaia/blockchain/state"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus"
	"github.com/kaiachain/kaia/consensus/bft"
	"github.com/kaiachain/kaia/consensus/istanbul"
	"github.com/kaiachain/kaia/crypto"
	"github.com/kaiachain/kaia/event"
	"github.com/kaiachain/kaia/kaiax/gov"
	"github.com/kaiachain/kaia/kaiax/valset"
	"github.com/kaiachain/kaia/kaiax/vrank"
	"github.com/kaiachain/kaia/log"
	"github.com/kaiachain/kaia/networks/p2p"
	"github.com/kaiachain/kaia/networks/rpc"
	"github.com/kaiachain/kaia/params"
)

const (
	inmemoryPeers    = 200
	inmemoryMessages = 4096
	fetcherID        = "kaiabft"
	chainInitTimeout = 30 * time.Second
)

var (
	logger = log.NewModuleLogger(log.ConsensusIstanbulBackend)

	// errStoppedEngine wraps the istanbul sentinel so the CN handler keeps
	// peers whose consensus messages arrive while the engine is stopped.
	errStoppedEngine = fmt.Errorf("kaiabft: %w", istanbul.ErrStoppedEngine)
	errStartedEngine = errors.New("kaiabft: started engine")
	errDecodeFailed  = errors.New("kaiabft: fail to decode message")
	errNoChainReader = errors.New("kaiabft: chain is nil, --mine option might be missing")
	errNoModule      = errors.New("kaiabft: essential kaiax module not registered")
	errInvalidPeer   = errors.New("kaiabft: invalid peer address")
)

// Opts bundles the inputs needed to instantiate a kaiabft consensus engine.
type Opts struct {
	Timeout    uint64            // Round-change timeout in milliseconds
	PrivateKey *ecdsa.PrivateKey // Consensus message signing key
	NodeType   common.ConnType   // CN, PN, or EN
	Sealer     consensus.Sealer  // Shared BFT seal operations
}

// New creates a new kaiabft consensus engine.
func New(opts *Opts) consensus.Engine {
	recentMessages, _ := lru.NewARC(inmemoryPeers)
	knownMessages, _ := lru.NewARC(inmemoryMessages)
	b := &backend{
		timeout:        opts.Timeout,
		privateKey:     opts.PrivateKey,
		address:        crypto.PubkeyToAddress(opts.PrivateKey.PublicKey),
		sealer:         opts.Sealer,
		nodetype:       opts.NodeType,
		eventMux:       new(event.TypeMux),
		recentMessages: recentMessages,
		knownMessages:  knownMessages,
		chainInitCh:    make(chan struct{}),
		metrics:        bft.NewCoreMetrics("consensus/istanbul/core"),
	}
	b.currentView.Store(&bft.View{Sequence: big.NewInt(0), Round: big.NewInt(0)})
	return b
}

// run is the time between a Start and the next Stop.
type run struct {
	executor consensus.Executor
}

// build is one block build of SubmitTransactions.
type build struct {
	run    *run
	parent common.Hash
	block  *types.Block // set when the block is ready and its Seal waits
	done   bool         // set when result has the outcome
	result chan *consensus.ExecutionResult
}

// backend implements consensus.Engine and consensus.Handler.
type backend struct {
	timeout    uint64
	privateKey *ecdsa.PrivateKey
	address    common.Address
	sealer     consensus.Sealer
	nodetype   common.ConnType

	chain    consensus.ChainReader
	eventMux *event.TypeMux

	// Core state machine. The metrics outlive it: a restart creates a new
	// machine, and a name can be registered only once.
	metrics     *bft.CoreMetrics
	machine     *machine
	coreStarted atomic.Bool
	coreMu      sync.Mutex

	// Block builds and the Seal, the call of seal that waits for the decision of its
	// block. It ends when its block is decided or its height is over. It goes on when
	// another block is decided: if that block cannot be stored, this node may still
	// propose its own.
	sealMu            sync.Mutex
	run               *run   // nil while the engine is stopped; a build of another run is ignored
	building          *build // the running build
	sealHeight        uint64 // the height being decided; a Seal below it is over
	sealNum           uint64 // block number of the Seal waiting on commitCh
	proposedBlockHash common.Hash
	commitCh          chan *types.Block

	// P2P message caching
	broadcaster    consensus.Broadcaster
	recentMessages *lru.ARCCache
	knownMessages  *lru.ARCCache
	currentView    atomic.Value // *bft.View

	// Kaiax modules
	valsetModule valset.ValsetModule
	vrankModule  vrank.VRankModule

	// VRank relay of accepted PRE-PREPAREs (see vrank.go).
	prepreparedSub *event.TypeMuxSubscription
	prepreparedWg  sync.WaitGroup

	// Peer registration gating
	chainInitCh   chan struct{}
	chainInitOnce sync.Once

	// Speculative execution. specCache is nil if the chain is not a BlockChain.
	specCache  *blockchain.SpeculativeResultCache
	specCancel context.CancelFunc
	specWg     sync.WaitGroup
	txLookup   func(common.Hash) *types.Transaction // finds a transaction in the pool, or nil
}

// ---------------------------------------------------------------------------
// consensus.Engine implementation
// ---------------------------------------------------------------------------

func (b *backend) RegisterKaiaxModules(_ gov.GovModule, mValset valset.ValsetModule) {
	b.valsetModule = mValset
}

func (b *backend) RegisterVRankModule(m vrank.VRankModule) { b.vrankModule = m }

func (b *backend) Start(chain consensus.ChainReader, executor consensus.Executor) error {
	b.coreMu.Lock()
	defer b.coreMu.Unlock()
	if b.coreStarted.Load() {
		return errStartedEngine
	}

	defer b.SignalPeerRegistrable()

	// A restart passes the same chain. Do not write it again: ValidatePeerType and
	// a build that is still running can read it at the same time.
	if b.chain != chain {
		b.chain = chain
	}

	if bc, ok := chain.(*blockchain.BlockChain); ok {
		b.specCache = bc.SpeculativeCache()
		b.txLookup = bc.TxLookup()
	}

	// The machine asks for the first block before it returns from start.
	b.setRun(&run{executor: executor})
	b.startPrepreparedRelay()
	previous := b.machine
	b.machine = newMachine(b)
	if previous != nil {
		b.machine.proposedView = previous.proposedView
	}
	b.machine.start()

	b.coreStarted.Store(true)
	// NewChainHead ignores a block that is stored before this point.
	go b.eventMux.Post(chainHeadEvent{})
	return nil
}

func (b *backend) Stop() error {
	b.coreMu.Lock()
	defer b.coreMu.Unlock()
	b.SignalPeerRegistrable()
	if !b.coreStarted.Load() {
		return errStoppedEngine
	}
	b.setRun(nil)
	b.stopPrepreparedRelay()
	b.machine.stop()
	b.cancelSpeculativeExecution()
	b.specWg.Wait()
	b.coreStarted.Store(false)
	return nil
}

// SubmitTransactions builds a block from txs and returns the channel that gets it
// once the network decides it, or nil if this node has nothing to store. It returns
// no channel while the engine is stopped.
//
// The state machine can ask for a block again while the build for the same parent
// is running. That build goes on, because the worker follows only the channel of its
// last call. If its block is ready, the block is proposed again. If its block is
// decided already, the worker gets the channel that still has it.
func (b *backend) SubmitTransactions(txs *types.TransactionsByPriceAndNonce, statedb *state.StateDB, header *types.Header, mux *event.TypeMux) <-chan *consensus.ExecutionResult {
	b.sealMu.Lock()
	defer b.sealMu.Unlock()
	if b.run == nil {
		return nil
	}
	if cur := b.building; cur != nil && cur.run == b.run && cur.parent == header.ParentHash {
		switch {
		case cur.done:
			if len(cur.result) > 0 {
				return cur.result
			}
		case cur.block == nil:
			return cur.result
		case !b.hasBadProposal(cur.block.Hash()):
			go b.eventMux.Post(requestEvent{run: cur.run, Proposal: cur.block})
			return cur.result
		}
	}
	bd := &build{run: b.run, parent: header.ParentHash, result: make(chan *consensus.ExecutionResult, 1)}
	b.building = bd

	go func() {
		result := b.buildBlock(bd, txs, statedb, header, mux)
		b.sealMu.Lock()
		defer b.sealMu.Unlock()
		bd.done = true
		bd.result <- result
		if result == nil && b.building == bd {
			b.building = nil
		}
	}()
	return bd.result
}

// buildBlock executes txs, seals the block and waits for the decision. It returns
// nil if this node does not store the block itself.
func (b *backend) buildBlock(bd *build, txs *types.TransactionsByPriceAndNonce, statedb *state.StateDB, header *types.Header, mux *event.TypeMux) (result *consensus.ExecutionResult) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error("SubmitTransactions panic", "err", r)
			result = nil
		}
	}()

	// A height that the state machine has not reached yet starts at round 0.
	round := uint64(0)
	if cv, ok := b.currentView.Load().(*bft.View); ok && cv.Sequence.Cmp(header.Number) == 0 {
		round = cv.Round.Uint64()
	}
	proposer, err := b.valsetModule.GetProposer(header.Number.Uint64(), round)
	if err != nil {
		logger.Warn("Failed to resolve proposer for local block execution",
			"number", header.Number.Uint64(), "round", round, "self", b.address, "err", err)
	} else if proposer != b.address {
		logger.Debug("Skipping local block execution on non-proposer",
			"number", header.Number.Uint64(), "round", round, "proposer", proposer)
		return nil
	}

	validators, err := b.valsetModule.GetQualifiedValidators(header.Number.Uint64())
	if err != nil {
		return nil
	}
	// Only qualified validators produce a block. Others skip here instead
	// of executing and then failing authorization at seal.
	if !valset.NewAddressSet(validators).Contains(b.address) {
		return nil
	}
	if err := b.sealer.WriteValidators(header, validators); err != nil {
		return nil
	}

	// Two builds can overlap when a new height starts while the previous
	// one is still executing. Each build uses its own executor, so that
	// one cannot finalize with the state or the header of the other.
	executor := bd.run.executor.Clone()
	if err := executor.ResetWithState(statedb, header); err != nil {
		return nil
	}

	executeStart := time.Now()
	result, err = executor.Execute(txs, mux)
	if err != nil {
		return nil
	}
	result.ExecuteTime = time.Since(executeStart)

	finalizeStart := time.Now()
	block, err := executor.FinalizeState(result)
	if err != nil {
		return nil
	}
	result.FinalizeTime = time.Since(finalizeStart)
	result.Block = block

	logger.Info("Prepared new block",
		"number", result.Block.Number(),
		"hash", result.Block.Hash(),
		"txs", len(result.Txs),
		"elapsed", common.PrettyDuration(result.ExecuteTime+result.FinalizeTime),
		"executeTime", common.PrettyDuration(result.ExecuteTime),
		"finalizeTime", common.PrettyDuration(result.FinalizeTime))

	sealStart := time.Now()
	sealedBlock, err := b.seal(bd, block)
	result.SealTime = time.Since(sealStart)

	if err != nil {
		logger.Error("Failed to seal block", "err", err, "sealTime", result.SealTime)
		return nil
	}
	if sealedBlock == nil {
		logger.Debug("Seal ended without a block", "number", block.Number(), "sealTime", result.SealTime)
		return nil
	}

	logger.Info("Successfully sealed new block", "number", sealedBlock.Number(), "hash", sealedBlock.Hash(), "sealTime", result.SealTime)
	result.Block = sealedBlock
	return result
}

func (b *backend) APIs(chain consensus.ChainReader) []rpc.API {
	return []rpc.API{
		{
			Namespace: "istanbul",
			Version:   "1.0",
			Service:   &api{chain: chain, backend: b},
			Public:    true,
		},
	}
}

func (b *backend) PurgeCache() {}

func (b *backend) SubscribeNewSequence() *event.TypeMuxSubscription {
	return b.eventMux.Subscribe(consensus.NewSequenceEvent{})
}

// ---------------------------------------------------------------------------
// consensus.Handler implementation
// ---------------------------------------------------------------------------

func (b *backend) HandleMsg(addr common.Address, msg p2p.Msg) (bool, error) {
	if msg.Code != consensus.ConsensusMsgCode {
		return false, nil
	}

	ev, shouldPost, err := b.prepareMessageEvent(addr, msg)
	if err != nil || !shouldPost {
		return true, err
	}

	// Post outside coreMu and synchronously: a slow consumer then slows this
	// peer down and cannot block Start or Stop.
	return true, b.eventMux.Post(ev)
}

// prepareMessageEvent validates an incoming consensus envelope and records its
// duplicate-cache state under coreMu. HandleMsg posts the event after coreMu
// is released.
func (b *backend) prepareMessageEvent(addr common.Address, msg p2p.Msg) (messageEvent, bool, error) {
	b.coreMu.Lock()
	defer b.coreMu.Unlock()

	if !b.coreStarted.Load() {
		return messageEvent{}, false, errStoppedEngine
	}

	var cmsg bft.ConsensusMsg
	if err := msg.Decode(&cmsg); err != nil {
		return messageEvent{}, false, errDecodeFailed
	}
	data := cmsg.Payload
	hash := bft.RLPHash(data)

	// Mark peer's message.
	var m *lru.ARCCache
	ms, ok := b.recentMessages.Get(addr)
	if ok {
		m, _ = ms.(*lru.ARCCache)
	} else {
		m, _ = lru.NewARC(inmemoryMessages)
		b.recentMessages.Add(addr, m)
	}
	m.Add(hash, true)

	// Deduplicate.
	if _, ok := b.knownMessages.Get(hash); ok {
		return messageEvent{}, false, nil
	}
	b.knownMessages.Add(hash, true)

	return messageEvent{
		Payload: data,
		Hash:    cmsg.PrevHash,
	}, true, nil
}

func (b *backend) NewChainHead() error {
	// Do not take coreMu here. NewChainHead runs on the worker loop, and a
	// coreMu holder can block waiting on that loop (Start posts a new-sequence
	// event the worker consumes), so locking risks a deadlock.
	if !b.coreStarted.Load() {
		return errStoppedEngine
	}
	go b.eventMux.Post(chainHeadEvent{})
	return nil
}

func (b *backend) SetBroadcaster(broadcaster consensus.Broadcaster) {
	b.broadcaster = broadcaster
	if b.nodetype == common.CONSENSUSNODE {
		b.broadcaster.RegisterValidator(common.CONSENSUSNODE, b)
	}
}

// ---------------------------------------------------------------------------
// Peer validation (p2p.PeerTypeValidator)
// ---------------------------------------------------------------------------

func (b *backend) ValidatePeerType(addr common.Address) error {
	select {
	case <-b.chainInitCh:
	case <-time.After(chainInitTimeout):
		return errNoChainReader
	}
	if b.chain == nil {
		return errNoChainReader
	}
	if b.valsetModule == nil {
		return errNoModule
	}
	// The CN peer list differs from the council after the Permissionless fork.
	// A nil list disables the filter.
	//
	// The valset module needs the state, which ends at the block head, and the
	// header data, which ends at the header head. Above the lower of the two the
	// read can return a nil list.
	num := min(b.chain.CurrentBlock().NumberU64(), b.chain.CurrentHeader().Number.Uint64()) + 1
	cnPeers, err := b.valsetModule.GetCNPeers(num)
	if err != nil {
		return errInvalidPeer
	}
	if cnPeers == nil {
		return nil
	}
	if valset.NewAddressSet(cnPeers).Contains(addr) {
		return nil
	}
	return errInvalidPeer
}

// SetChain sets the chain of a node that never calls Start. Peers become
// registrable with SignalPeerRegistrable.
func (b *backend) SetChain(chain consensus.ChainReader) {
	b.chain = chain
}

// SignalPeerRegistrable unblocks ValidatePeerType so that peers can be
// registered. Safe to call multiple times; only the first call has effect.
func (b *backend) SignalPeerRegistrable() {
	b.chainInitOnce.Do(func() { close(b.chainInitCh) })
}

// ---------------------------------------------------------------------------
// Seal — triggers BFT consensus on a proposed block
// ---------------------------------------------------------------------------

func (b *backend) seal(bd *build, block *types.Block) (*types.Block, error) {
	block, err := b.updateBlock(block)
	if err != nil {
		return nil, err
	}

	commitCh := b.initSealState(bd, block)
	if commitCh == nil {
		return nil, nil
	}

	go b.eventMux.Post(requestEvent{run: bd.run, Proposal: block})

	return <-commitCh, nil // nil if the Seal has ended without a block
}

func (b *backend) updateBlock(block *types.Block) (*types.Block, error) {
	header := block.Header()
	if header != nil && header.Number != nil && header.Number.Uint64() > 0 {
		parent := b.chain.GetHeader(header.ParentHash, header.Number.Uint64()-1)
		if parent == nil || parent.Hash() != header.ParentHash || parent.Number.Uint64()+1 != header.Number.Uint64() {
			return nil, consensus.ErrUnknownAncestor
		}
	}
	if b.valsetModule == nil {
		return nil, errNoModule
	}
	qualified, err := b.valsetModule.GetQualifiedValidators(header.Number.Uint64())
	if err != nil {
		return nil, err
	}
	if !valset.NewAddressSet(qualified).Contains(b.address) {
		return nil, consensus.ErrUnauthorized
	}
	authorSeal, err := b.sealer.MakeAuthorSeal(header)
	if err != nil {
		return nil, err
	}
	if err := b.sealer.WriteAuthorSeal(header, authorSeal); err != nil {
		return nil, err
	}
	return block.WithSeal(header), nil
}

// setRun ends the Seal of the previous run and starts the given one.
func (b *backend) setRun(r *run) {
	b.sealMu.Lock()
	defer b.sealMu.Unlock()
	b.run = r
	b.sealHeight = 0
	b.releaseSeal()
}

// initSealState returns the channel that a Seal waits on. It returns nil for a
// build of an earlier run and for a block of a height that is over.
func (b *backend) initSealState(bd *build, block *types.Block) chan *types.Block {
	b.sealMu.Lock()
	defer b.sealMu.Unlock()
	number := block.NumberU64()
	if bd.run != b.run || number < b.sealHeight {
		return nil
	}
	// The worker can be one height ahead of the state machine. A late Seal of the
	// older block leaves the newer one alone.
	if b.commitCh != nil && number < b.sealNum {
		return nil
	}
	b.releaseSeal()
	bd.block = block
	b.sealNum = number
	b.proposedBlockHash = block.Hash()
	b.commitCh = make(chan *types.Block, 1)
	return b.commitCh
}

// startSealHeight ends the Seal of a height below number.
func (b *backend) startSealHeight(number uint64) {
	b.sealMu.Lock()
	defer b.sealMu.Unlock()
	b.sealHeight = number
	if b.sealNum < number {
		b.releaseSeal()
	}
}

// releaseSeal detaches the waiting Seal, which gets no block unless commit has sent
// it one. The caller holds sealMu.
func (b *backend) releaseSeal() {
	if b.commitCh != nil {
		close(b.commitCh)
	}
	b.commitCh = nil
	b.proposedBlockHash = common.Hash{}
}

// ---------------------------------------------------------------------------
// Verify, Commit, Broadcast — called from the state machine
// ---------------------------------------------------------------------------

func (b *backend) verify(proposal bft.Proposal) (time.Duration, error) {
	block, ok := proposal.(*types.Block)
	if !ok {
		return 0, errors.New("kaiabft: invalid proposal type")
	}
	if b.chain.HasBadBlock(block.Hash()) {
		return 0, blockchain.ErrBlacklistedHash
	}
	if err := b.verifyBody(block); err != nil {
		return 0, err
	}
	// The block hash does not cover the committed seals. After the Permissionless
	// fork istanbul refuses a proposal that already has some.
	if b.isPermissionlessAt(block.NumberU64()) {
		sealed, err := proposalCarriesCommittedSeals(block.Header())
		if err != nil {
			return 0, err
		}
		if sealed {
			return 0, consensus.ErrInvalidCommittedSeals
		}
	}
	// A proposal has no committed seals yet. ValidateProposalHeader applies every
	// other header rule.
	err := b.chain.ValidateProposalHeader(block.Header())
	if err == nil {
		return 0, nil
	}
	if err == consensus.ErrFutureBlock {
		return time.Until(time.Unix(block.Header().Time.Int64(), 0)), consensus.ErrFutureBlock
	}
	return 0, err
}

// verifyBody checks the size, the transaction root, the gas prices and the blobs of a
// proposal.
func (b *backend) verifyBody(block *types.Block) error {
	// check EIP-7934 RLP-encoded block size cap
	if b.chain.Config().IsOsakaForkEnabled(block.Number()) && block.Size() > params.MaxBlockSize {
		return blockchain.ErrBlockOversized
	}
	header := block.Header()
	txnHash := types.DeriveTransactionsRoot(block.Transactions(), block.Number())
	if txnHash != header.TxHash {
		return errors.New("kaiabft: mismatch transaction hashes")
	}
	baseFee := header.BaseFee
	var blobs int
	for _, tx := range block.Transactions() {
		if baseFee != nil && baseFee.Cmp(tx.GasPrice()) > 0 {
			return fmt.Errorf("invalid GasPrice: txHash %x, GasPrice %d, BaseFee %d", tx.Hash(), tx.GasPrice(), baseFee)
		}
		blobs += len(tx.BlobHashes())
		if tx.Type() == types.TxTypeEthereumBlob {
			sidecar := tx.BlobTxSidecar()
			if sidecar == nil {
				return errors.New("kaiabft: no blob sidecar for blob tx")
			}
			if err := sidecar.ValidateWithBlobHashes(tx.BlobHashes()); err != nil {
				return err
			}
		}
	}
	if header.BlobGasUsed != nil {
		if want := *header.BlobGasUsed / params.BlobTxBlobGasPerBlob; uint64(blobs) != want {
			return fmt.Errorf("blob gas used mismatch (header %v, calculated %v)", *header.BlobGasUsed, blobs*params.BlobTxBlobGasPerBlob)
		}
	} else if blobs > 0 {
		return errors.New("data blobs present in block body")
	}
	return nil
}

func (b *backend) commit(proposal bft.Proposal, seals [][]byte) error {
	block, ok := proposal.(*types.Block)
	if !ok {
		return errors.New("kaiabft: invalid proposal type")
	}
	proposalHash := proposal.Hash()
	h := block.Header()
	round := b.currentView.Load().(*bft.View).Round.Int64()
	b.sealer.WriteRound(h, round)
	if err := b.sealer.WriteCommittedSeals(h, seals); err != nil {
		return err
	}
	block = block.WithSeal(h)

	logger.Info("Committed", "number", proposal.Number().Uint64(), "hash", proposalHash, "address", b.address)

	b.sealMu.Lock()
	if b.commitCh != nil && b.proposedBlockHash == proposalHash {
		// The worker stores the block with the state that it already has.
		b.commitCh <- block
		b.releaseSeal()
		b.sealMu.Unlock()
		return nil
	}
	b.sealMu.Unlock()

	if b.broadcaster != nil {
		b.broadcaster.Enqueue(fetcherID, block)
	}
	return nil
}

func (b *backend) gossipSubPeer(prevHash common.Hash, payload []byte) {
	targets := b.getTargetReceivers()
	if targets == nil {
		return
	}
	hash := bft.RLPHash(payload)
	b.knownMessages.Add(hash, true)

	if b.broadcaster == nil || len(targets) == 0 {
		return
	}
	ps := b.broadcaster.FindCNPeers(targets)
	for addr, p := range ps {
		ms, ok := b.recentMessages.Get(addr)
		var m *lru.ARCCache
		if ok {
			m, _ = ms.(*lru.ARCCache)
			if _, k := m.Get(hash); k {
				continue
			}
		} else {
			m, _ = lru.NewARC(inmemoryMessages)
		}
		m.Add(hash, true)
		b.recentMessages.Add(addr, m)
		go p.Send(consensus.ConsensusMsgCode, &bft.ConsensusMsg{PrevHash: prevHash, Payload: payload})
	}
}

func (b *backend) getTargetReceivers() map[common.Address]bool {
	if b.valsetModule == nil {
		return nil
	}
	cv, ok := b.currentView.Load().(*bft.View)
	if !ok {
		return nil
	}
	num := cv.Sequence.Uint64()
	targets := make(map[common.Address]bool)
	for i := range 2 {
		round := cv.Round.Uint64() + uint64(i)
		committee, err := b.valsetModule.GetCommittee(num, round)
		if err != nil {
			return nil
		}
		committeeSet := valset.NewAddressSet(committee)
		if i == 0 && !committeeSet.Contains(b.address) {
			return nil
		}
		for _, val := range committee {
			if val != b.address {
				targets[val] = true
			}
		}
	}
	return targets
}

func (b *backend) sign(data []byte) ([]byte, error) {
	hashData := crypto.Keccak256([]byte(data))
	return crypto.Sign(hashData, b.privateKey)
}

func (b *backend) hasBadProposal(hash common.Hash) bool {
	if b.chain == nil {
		return false
	}
	return b.chain.HasBadBlock(hash)
}

// proposalRound returns the round stored in the matching block, and whether
// the block exists.
func (b *backend) proposalRound(hash common.Hash, number *big.Int) (byte, bool) {
	header := b.chain.GetHeader(hash, number.Uint64())
	if header == nil {
		return 0, false
	}
	round, err := b.sealer.Round(header)
	if err != nil {
		return 0, false
	}
	return round, true
}

// isPermissionlessAt reports whether the Permissionless fork is enabled at num.
func (b *backend) isPermissionlessAt(num uint64) bool {
	return b.chain.Config().IsPermissionlessForkEnabled(new(big.Int).SetUint64(num))
}

// committedSealPreimage returns what a COMMIT seal for (view, digest) signs:
// the digest and the COMMIT code, followed by the round after the
// Permissionless fork.
func (b *backend) committedSealPreimage(view *bft.View, digest common.Hash) []byte {
	if b.isPermissionlessAt(view.Sequence.Uint64()) {
		return istanbul.PrepareCommittedSealWithRound(digest, byte(view.Round.Uint64()))
	}
	return istanbul.PrepareCommittedSeal(digest)
}

// ---------------------------------------------------------------------------
// Speculative execution
// ---------------------------------------------------------------------------

// startSpeculativeExecution executes an accepted proposal in a goroutine while the
// votes are collected, and puts the result in the speculative cache, so that
// InsertChain does not execute the block again. There is nothing to do for a block
// that this node built or executed before and that a later round proposes again.
func (b *backend) startSpeculativeExecution(proposal bft.Proposal) {
	block, ok := proposal.(*types.Block)
	if !ok || b.specCache == nil {
		return
	}
	hash := block.Hash()
	b.sealMu.Lock()
	r, own := b.run, b.proposedBlockHash == hash
	b.sealMu.Unlock()
	if r == nil || own || b.specCache.HasResult(hash) {
		return
	}

	b.cancelSpeculativeExecution()
	ctx, cancel := context.WithCancel(context.Background())
	b.specCancel = cancel

	entry := b.specCache.Reserve(hash)
	b.specWg.Add(1)
	go func() {
		defer b.specWg.Done()
		defer cancel()
		result, err := b.executeProposal(ctx, r.executor, block)
		entry.Complete(result, err)
		switch {
		case err == nil:
			logger.Debug("Speculative execution completed",
				"number", block.NumberU64(), "hash", hash, "txs", len(block.Transactions()))
		case errors.Is(err, context.Canceled):
			logger.Debug("Speculative execution cancelled", "number", block.NumberU64(), "hash", hash)
		default:
			logger.Warn("Speculative execution failed", "number", block.NumberU64(), "hash", hash, "err", err)
		}
	}()
}

// executeProposal executes a block like InsertChain does. The block is not decided
// yet, so a panic only fails this execution. If the block is decided, InsertChain
// executes it again.
func (b *backend) executeProposal(ctx context.Context, executor consensus.Executor, block *types.Block) (result *blockchain.SpeculativeResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			result, err = nil, fmt.Errorf("panic: %v", r)
		}
	}()

	parent := b.chain.GetHeader(block.ParentHash(), block.NumberU64()-1)
	if parent == nil {
		return nil, errors.New("parent header not found")
	}

	// Copy the senders from the pool and recover the others in the background.
	signer := types.MakeSigner(b.chain.Config(), block.Number())
	blockchain.WarmSenders(signer, block, b.txLookup)

	// Load the accounts into the trie cache until the execution ends.
	b.specWg.Add(1)
	go func() {
		defer b.specWg.Done()
		blockchain.PrefetchBlockState(ctx, b.chain, parent.Root, block.Transactions(), signer)
	}()

	// PrunableStateAt marks obsolete trie nodes for live pruning the same way
	// InsertChain's normal path does; falls back to StateAt when pruning is disabled.
	parentState, err := b.chain.PrunableStateAt(parent.Root, parent.Number.Uint64())
	if err != nil {
		return nil, err
	}
	executor = executor.Clone()
	if err := executor.ResetWithState(parentState, block.Header()); err != nil {
		return nil, err
	}

	res, err := executor.ProcessBlock(ctx, block.Transactions())
	if err != nil {
		return nil, err
	}
	return &blockchain.SpeculativeResult{
		State:            res.State,
		Receipts:         res.Receipts,
		Logs:             res.Logs,
		UsedGas:          res.UsedGas,
		InternalTxTraces: res.InternalTxTraces,
		ProcessStats: blockchain.ProcessStats{
			BeforeApplyTxs: res.BeforeApplyTxs,
			AfterApplyTxs:  res.AfterApplyTxs,
			AfterFinalize:  res.AfterFinalize,
		},
		// InsertChain compares these with the header and does not derive them again.
		Bloom:       types.CreateBloom(res.Receipts),
		ReceiptHash: types.DeriveReceiptsRoot(res.Receipts, block.Number()),
	}, nil
}

// cancelSpeculativeExecution stops the running speculative execution before its next
// transaction.
func (b *backend) cancelSpeculativeExecution() {
	if b.specCancel != nil {
		b.specCancel()
		b.specCancel = nil
	}
}

// ---------------------------------------------------------------------------
// Internal event types used by the state machine
// ---------------------------------------------------------------------------

type requestEvent struct {
	run      *run // the run that built the block
	Proposal bft.Proposal
}

type messageEvent struct {
	Hash    common.Hash
	Payload []byte
}

type chainHeadEvent struct{}

type backlogEvent struct {
	src common.Address
	msg *wireMessage
}

type timeoutEvent struct {
	nextView *bft.View
}
