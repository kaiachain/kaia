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

// Package kaiabft implements a BFT consensus engine.
//
// The engine is not ready for use: after the Permissionless fork it refuses every
// round above zero, because it does not implement recovery with prepared
// certificates.
package kaiabft

import (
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
		commitCh:       make(chan *types.Result, 1),
		recentMessages: recentMessages,
		knownMessages:  knownMessages,
		chainInitCh:    make(chan struct{}),
		metrics:        bft.NewCoreMetrics("consensus/istanbul/core"),
	}
	b.currentView.Store(&bft.View{Sequence: big.NewInt(0), Round: big.NewInt(0)})
	return b
}

// backend implements consensus.Engine and consensus.Handler.
type backend struct {
	timeout    uint64
	privateKey *ecdsa.PrivateKey
	address    common.Address
	sealer     consensus.Sealer
	nodetype   common.ConnType

	chain    consensus.ChainReader
	executor consensus.Executor
	eventMux *event.TypeMux

	// Core state machine. The metrics outlive it: a restart creates a new
	// machine, and a name can be registered only once.
	metrics     *bft.CoreMetrics
	machine     *machine
	coreStarted atomic.Bool
	coreMu      sync.Mutex

	// Seal synchronization
	commitCh          chan *types.Result
	proposedBlockHash common.Hash
	sealMu            sync.Mutex
	sealSkippedNum    uint64 // block number that was committed before its Seal started (0 = none)
	sealNum           uint64 // block number of the Seal waiting on commitCh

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

	// Clear previous seal state.
	b.sealMu.Lock()
	b.proposedBlockHash = common.Hash{}
	b.sealSkippedNum = 0
	if b.commitCh != nil {
		close(b.commitCh)
	}
	b.commitCh = nil
	b.sealMu.Unlock()

	defer b.SignalPeerRegistrable()

	b.chain = chain
	b.executor = executor

	b.startPrepreparedRelay()
	b.machine = newMachine(b)
	b.machine.start()

	b.coreStarted.Store(true)
	return nil
}

func (b *backend) Stop() error {
	b.coreMu.Lock()
	defer b.coreMu.Unlock()
	b.SignalPeerRegistrable()
	if !b.coreStarted.Load() {
		return errStoppedEngine
	}
	b.sealMu.Lock()
	if b.commitCh != nil {
		close(b.commitCh)
		b.commitCh = nil
	}
	b.sealMu.Unlock()
	b.stopPrepreparedRelay()
	b.machine.stop()
	b.coreStarted.Store(false)
	return nil
}

func (b *backend) SubmitTransactions(txs *types.TransactionsByPriceAndNonce, statedb *state.StateDB, header *types.Header, mux *event.TypeMux) <-chan *consensus.ExecutionResult {
	resultCh := make(chan *consensus.ExecutionResult, 1)

	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("SubmitTransactions panic", "err", r)
				resultCh <- nil
			}
		}()

		validators, err := b.valsetModule.GetQualifiedValidators(header.Number.Uint64())
		if err != nil {
			resultCh <- nil
			return
		}
		// Only qualified validators produce a block. Others skip here instead
		// of executing and then failing authorization at seal.
		if !valset.NewAddressSet(validators).Contains(b.address) {
			resultCh <- nil
			return
		}
		if err := b.sealer.WriteValidators(header, validators); err != nil {
			resultCh <- nil
			return
		}

		// Two builds can overlap when a new height starts while the previous
		// one is still executing. Each build uses its own executor, so that
		// one cannot finalize with the state or the header of the other.
		executor := b.executor.Clone()
		if err := executor.ResetWithState(statedb, header); err != nil {
			resultCh <- nil
			return
		}

		executeStart := time.Now()
		result, err := executor.Execute(txs, mux)
		if err != nil {
			resultCh <- nil
			return
		}
		result.ExecuteTime = time.Since(executeStart)

		finalizeStart := time.Now()
		block, err := executor.FinalizeState(result)
		if err != nil {
			resultCh <- nil
			return
		}
		result.FinalizeTime = time.Since(finalizeStart)
		result.Block = block

		// Log block preparation completion (all validators log this, before seal)
		logger.Info("Prepared new block",
			"number", result.Block.Number(),
			"hash", result.Block.Hash(),
			"txs", len(result.Txs),
			"elapsed", common.PrettyDuration(result.ExecuteTime+result.FinalizeTime),
			"executeTime", common.PrettyDuration(result.ExecuteTime),
			"finalizeTime", common.PrettyDuration(result.FinalizeTime))

		sealStart := time.Now()
		sealedBlock, err := b.seal(block)
		result.SealTime = time.Since(sealStart)

		if err != nil {
			logger.Error("Failed to seal block", "err", err, "sealTime", result.SealTime)
			resultCh <- nil
			return
		}
		if sealedBlock == nil {
			logger.Debug("Seal skipped, not the proposer", "number", block.Number(), "sealTime", result.SealTime)
			resultCh <- nil
			return
		}

		logger.Info("Successfully sealed new block", "number", sealedBlock.Number(), "hash", sealedBlock.Hash(), "sealTime", result.SealTime)
		result.Block = sealedBlock
		resultCh <- result
	}()

	return resultCh
}

func (b *backend) APIs(chain consensus.ChainReader) []rpc.API {
	return nil
}

func (b *backend) PurgeCache() {}

func (b *backend) SubscribeNewSequence() *event.TypeMuxSubscription {
	return b.eventMux.Subscribe(newSequenceEvent{})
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

func (b *backend) seal(block *types.Block) (*types.Block, error) {
	header := block.Header()
	number := header.Number.Uint64()

	block, err := b.updateBlock(block)
	if err != nil {
		return nil, err
	}

	commitCh := b.initSealState(number, block.Hash())
	if commitCh == nil {
		return nil, nil
	}
	defer b.cleanupSealState(commitCh)

	go b.eventMux.Post(requestEvent{Proposal: block})

	for result := range commitCh {
		if result == nil {
			return nil, nil
		}
		header := block.Header()
		b.sealer.WriteRound(header, result.Round)
		block = block.WithSeal(header)
		if block.Hash() == result.Block.Hash() {
			return result.Block, nil
		}
	}
	return nil, nil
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

// initSealState returns the channel that a Seal waits on, or nil if the Seal
// has nothing to wait for.
func (b *backend) initSealState(number uint64, blockHash common.Hash) chan *types.Result {
	b.sealMu.Lock()
	defer b.sealMu.Unlock()
	if b.sealSkippedNum == number {
		b.sealSkippedNum = 0
		return nil
	}
	if b.commitCh != nil {
		// A Seal for an older block that starts late leaves the current one alone.
		if number < b.sealNum {
			return nil
		}
		// Release the previous Seal, which waits forever if this node never
		// commits its block itself.
		close(b.commitCh)
	}
	b.sealNum = number
	b.proposedBlockHash = blockHash
	b.commitCh = make(chan *types.Result, 1)
	return b.commitCh
}

// cleanupSealState clears the state of the Seal that waited on commitCh, unless
// a newer Seal has replaced it.
func (b *backend) cleanupSealState(commitCh chan *types.Result) {
	b.sealMu.Lock()
	defer b.sealMu.Unlock()
	if b.commitCh != nil && b.commitCh != commitCh {
		return
	}
	b.proposedBlockHash = common.Hash{}
	b.commitCh = nil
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
		_, seals, err := b.sealer.RawSeals(block.Header())
		if err != nil {
			return 0, err
		}
		if len(seals) != 0 {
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
	if b.proposedBlockHash == proposalHash {
		if b.commitCh != nil {
			b.commitCh <- &types.Result{Block: block, Round: round}
		}
		b.sealMu.Unlock()
		return nil
	}
	// Release the waiting Seal. A Seal for this block that has not started yet
	// returns at once.
	number := proposal.Number().Uint64()
	if b.commitCh != nil {
		b.commitCh <- nil
	}
	if b.commitCh == nil || number > b.sealNum {
		b.sealSkippedNum = number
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
// Internal event types used by the state machine
// ---------------------------------------------------------------------------

type requestEvent struct {
	Proposal bft.Proposal
}

type messageEvent struct {
	Hash    common.Hash
	Payload []byte
}

type chainHeadEvent struct{}

type newSequenceEvent struct{}

type backlogEvent struct {
	src common.Address
	msg *wireMessage
}

type timeoutEvent struct {
	nextView *bft.View
}
