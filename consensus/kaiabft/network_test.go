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
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/kaiachain/kaia/blockchain/state"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus"
	"github.com/kaiachain/kaia/consensus/bft"
	"github.com/kaiachain/kaia/consensus/istanbul"
	istanbulBackend "github.com/kaiachain/kaia/consensus/istanbul/backend"
	"github.com/kaiachain/kaia/crypto"
	"github.com/kaiachain/kaia/event"
	gov_mock "github.com/kaiachain/kaia/kaiax/gov/mock"
	valset_mock "github.com/kaiachain/kaia/kaiax/valset/mock"
	"github.com/kaiachain/kaia/networks/p2p"
	"github.com/kaiachain/kaia/params"
	"github.com/kaiachain/kaia/rlp"
	"github.com/stretchr/testify/require"
)

// roundTimeout is the round-change timeout of round zero in milliseconds. It is
// the value that istanbul uses, so that both engines leave a round together.
const roundTimeout = 10000

// engineNet runs validators with complete engines, event loops and timers
// included, on the virtual clock of a synctest bubble. An engine is either this
// one or istanbul's, and only its public interface is used. A small worker loop and
// a block store take the place of the node: a block that a node stores also reaches
// the other nodes, as the block broadcast does.
type engineNet struct {
	t     *testing.T
	cfg   *params.ChainConfig
	addrs []common.Address
	nodes []*engineNode

	mu        sync.Mutex
	drop      func(m netMessage) bool
	proposals map[string]map[common.Hash]bool // blocks per proposer and view
}

// netMessage is a consensus message on its way to one node. It can come from a
// node that relays it; from is the node that signed it.
type netMessage struct {
	from, to   int
	code       uint64
	seq, round uint64
}

type engineNode struct {
	net     *engineNet
	id      int
	kaiabft bool
	engine  consensus.Engine
	chain   *netChain
	newSeq  *event.TypeMuxSubscription
	heads   chan struct{}
	quit    chan struct{}

	// Hooks that a test sets before the network starts.
	build   func(number uint64) error                             // runs while a block is built
	execute func(ctx context.Context, header *types.Header) error // runs while a proposal is executed
	arrive  func(block *types.Block)                              // runs before a block is stored
	store   func(block *types.Block) error                        // refuses a block
}

// netChain is the chain of one node.
type netChain struct {
	consensus.ChainReader
	cfg *params.ChainConfig

	mu     sync.Mutex
	blocks []*types.Block
	bad    map[common.Hash]bool
}

func (c *netChain) Config() *params.ChainConfig { return c.cfg }

func (c *netChain) CurrentBlock() *types.Block {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.blocks[len(c.blocks)-1]
}

func (c *netChain) CurrentHeader() *types.Header { return c.CurrentBlock().Header() }

func (c *netChain) GetHeader(hash common.Hash, number uint64) *types.Header {
	c.mu.Lock()
	defer c.mu.Unlock()
	if number < uint64(len(c.blocks)) && c.blocks[number].Hash() == hash {
		return c.blocks[number].Header()
	}
	return nil
}

func (c *netChain) HasBadBlock(hash common.Hash) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bad[hash]
}

func (c *netChain) ValidateProposalHeader(header *types.Header) error {
	if c.GetHeader(header.ParentHash, header.Number.Uint64()-1) == nil {
		return consensus.ErrUnknownAncestor
	}
	return nil
}

func (c *netChain) ValidateProposalExecution(*types.Block) error { return nil }

func (c *netChain) PrunableStateAt(common.Hash, uint64) (*state.StateDB, error) { return nil, nil }

// netExecutor builds an empty block that is different on every node.
type netExecutor struct {
	consensus.Executor
	node   *engineNode
	header atomic.Pointer[types.Header]
}

func (e *netExecutor) Clone() consensus.Executor { return &netExecutor{node: e.node} }

func (e *netExecutor) ResetWithState(_ *state.StateDB, header *types.Header) error {
	e.header.Store(header)
	return nil
}

func (e *netExecutor) Execute(*types.TransactionsByPriceAndNonce, *event.TypeMux) (*consensus.ExecutionResult, error) {
	if e.node.build != nil {
		if err := e.node.build(e.header.Load().Number.Uint64()); err != nil {
			return nil, err
		}
	}
	return &consensus.ExecutionResult{}, nil
}

func (e *netExecutor) ProcessBlock(ctx context.Context, _ []*types.Transaction) (*consensus.ExecutionResult, error) {
	return &consensus.ExecutionResult{}, e.node.execute(ctx, e.header.Load())
}

func (e *netExecutor) FinalizeState(*consensus.ExecutionResult) (*types.Block, error) {
	return types.NewBlock(e.header.Load(), nil, nil), nil
}

// newEngineNet must run inside synctest.Test. Each letter of engines is one node:
// k for this engine and i for istanbul's.
func newEngineNet(t *testing.T, cfg *params.ChainConfig, engines string) *engineNet {
	s := &engineNet{t: t, cfg: cfg, proposals: make(map[string]map[common.Hash]bool)}
	for i := range engines {
		key, err := crypto.ToECDSA(common.LeftPadBytes(big.NewInt(int64(i+1)).Bytes(), 32))
		require.NoError(t, err)
		s.addrs = append(s.addrs, crypto.PubkeyToAddress(key.PublicKey))
	}
	header := &types.Header{Number: new(big.Int), Time: big.NewInt(1), BlockScore: common.Big1}
	require.NoError(t, istanbul.NewSealerImpl(nil).WriteValidators(header, s.addrs))
	genesis := types.NewBlock(header, nil, nil)

	for i, letter := range engines {
		key, _ := crypto.ToECDSA(common.LeftPadBytes(big.NewInt(int64(i+1)).Bytes(), 32))
		n := &engineNode{
			net: s, id: i, kaiabft: letter == 'k',
			chain: &netChain{cfg: s.cfg, blocks: []*types.Block{genesis}, bad: make(map[common.Hash]bool)},
			heads: make(chan struct{}, 100),
			quit:  make(chan struct{}),
		}
		if n.kaiabft {
			n.engine = New(&Opts{Timeout: roundTimeout, PrivateKey: key, NodeType: common.CONSENSUSNODE, Sealer: istanbul.NewSealerImpl(key)})
		} else {
			n.engine = istanbulBackend.New(&istanbulBackend.BackendOpts{IstanbulConfig: istanbul.DefaultConfig, PrivateKey: key, NodeType: common.CONSENSUSNODE})
		}
		ctrl := gomock.NewController(t)
		mValset := valset_mock.NewMockValsetModule(ctrl)
		mValset.EXPECT().GetCouncil(gomock.Any()).Return(s.addrs, nil).AnyTimes()
		mValset.EXPECT().GetDemotedValidators(gomock.Any()).Return(nil, nil).AnyTimes()
		mValset.EXPECT().GetQualifiedValidators(gomock.Any()).Return(s.addrs, nil).AnyTimes()
		mValset.EXPECT().GetCommittee(gomock.Any(), gomock.Any()).Return(s.addrs, nil).AnyTimes()
		mValset.EXPECT().GetProposer(gomock.Any(), gomock.Any()).DoAndReturn(func(height, round uint64) (common.Address, error) {
			return s.addrs[s.proposer(height, round)], nil
		}).AnyTimes()
		n.engine.RegisterKaiaxModules(gov_mock.NewMockGovModule(ctrl), mValset)
		n.engine.(consensus.Handler).SetBroadcaster(&engineBroadcaster{node: n})
		n.newSeq = n.engine.SubscribeNewSequence()
		s.nodes = append(s.nodes, n)
	}
	return s
}

// proposer returns the node that proposes in a view. Node 0 proposes the first block.
func (s *engineNet) proposer(height, round uint64) int {
	return int((height - 1 + round) % uint64(len(s.addrs)))
}

func (s *engineNet) start() {
	for _, n := range s.nodes {
		go n.work()
	}
	for _, n := range s.nodes {
		require.NoError(s.t, n.engine.Start(n.chain, &netExecutor{node: n}))
	}
}

// stop ends the workers and their last builds, and then the engines. The bubble
// needs every goroutine to end.
func (s *engineNet) stop() {
	for _, n := range s.nodes {
		close(n.quit)
	}
	time.Sleep(time.Minute)
	for _, n := range s.nodes {
		require.NoError(s.t, n.engine.Stop())
	}
	time.Sleep(time.Minute)
}

// work is the part of the worker that an engine sees. Like the worker, it follows
// only the channel of its last SubmitTransactions call.
func (n *engineNode) work() {
	defer n.newSeq.Unsubscribe()
	var results <-chan *consensus.ExecutionResult
	for {
		select {
		case ev := <-n.newSeq.Chan():
			if !ev.Data.(consensus.NewSequenceEvent).IsProposer {
				continue
			}
			time.Sleep(time.Second) // the block interval
			head := n.chain.CurrentBlock()
			header := &types.Header{
				ParentHash: head.Hash(), Number: new(big.Int).Add(head.Number(), common.Big1),
				Time: big.NewInt(time.Now().Unix()), BlockScore: common.Big1,
				Rewardbase: n.net.addrs[n.id],
			}
			results = n.engine.SubmitTransactions(nil, nil, header, nil)
		case result := <-results:
			results = nil
			if result != nil {
				n.insert(result.Block)
			}
		case <-n.heads:
			n.engine.(consensus.Handler).NewChainHead()
		case <-n.quit:
			return
		}
	}
}

// insert stores a block on top of the chain and sends it to the other nodes.
func (n *engineNode) insert(block *types.Block) {
	if n.arrive != nil {
		n.arrive(block)
	}
	n.chain.mu.Lock()
	head := n.chain.blocks[len(n.chain.blocks)-1]
	if block.ParentHash() != head.Hash() || (n.store != nil && n.store(block) != nil) {
		n.chain.mu.Unlock()
		return
	}
	n.chain.blocks = append(n.chain.blocks, block)
	n.chain.mu.Unlock()

	n.heads <- struct{}{}
	for _, peer := range n.net.nodes {
		if peer != n {
			go peer.insert(block)
		}
	}
}

type engineBroadcaster struct{ node *engineNode }

func (eb *engineBroadcaster) Enqueue(_ string, block *types.Block) {
	go eb.node.insert(block)
}

func (eb *engineBroadcaster) FindPeers(map[common.Address]bool) map[common.Address]consensus.Peer {
	return nil
}

func (eb *engineBroadcaster) FindCNPeers(targets map[common.Address]bool) map[common.Address]consensus.Peer {
	peers := make(map[common.Address]consensus.Peer)
	for i, addr := range eb.node.net.addrs {
		if targets[addr] && i != eb.node.id {
			peers[addr] = &enginePeer{from: eb.node, to: eb.node.net.nodes[i]}
		}
	}
	return peers
}
func (eb *engineBroadcaster) GetCNPeers() map[common.Address]consensus.Peer            { return nil }
func (eb *engineBroadcaster) GetENPeers() map[common.Address]consensus.Peer            { return nil }
func (eb *engineBroadcaster) RegisterValidator(common.ConnType, p2p.PeerTypeValidator) {}

type enginePeer struct{ from, to *engineNode }

func (p *enginePeer) RegisterConsensusMsgCode(uint64) error { return nil }

func (p *enginePeer) Send(code uint64, data any) error {
	s := p.from.net
	var msg bft.Message
	if err := msg.FromPayloadForFork(data.(*bft.ConsensusMsg).Payload, s.isPermissionlessAt, nil); err != nil {
		return err
	}
	if !s.allow(&msg, p.to.id) {
		return nil
	}
	size, reader, err := rlp.EncodeToReader(data)
	if err != nil {
		return err
	}
	_, err = p.to.engine.(consensus.Handler).HandleMsg(p.from.net.addrs[p.from.id], p2p.Msg{Code: code, Size: uint32(size), Payload: reader})
	return err
}

func (s *engineNet) isPermissionlessAt(num uint64) bool {
	return s.cfg.IsPermissionlessForkEnabled(new(big.Int).SetUint64(num))
}

// allow records a proposal and applies the drop rule.
func (s *engineNet) allow(msg *bft.Message, to int) bool {
	view, err := msg.GetView()
	if err != nil {
		return false
	}
	m := netMessage{from: slices.Index(s.addrs, msg.Address), to: to, code: msg.Code, seq: view.Sequence.Uint64(), round: view.Round.Uint64()}
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.code == bft.MsgPreprepare {
		var pp *bft.Preprepare
		if err := msg.Decode(&pp); err != nil {
			return false
		}
		key := fmt.Sprintf("node %d, height %d, round %d", m.from, m.seq, m.round)
		if s.proposals[key] == nil {
			s.proposals[key] = make(map[common.Hash]bool)
		}
		s.proposals[key][pp.Proposal.Hash()] = true
	}
	return s.drop == nil || !s.drop(m)
}

// waitHeight waits until every node has stored the block of height, and checks that
// the nodes agree and that no node proposed two blocks in one view.
func (s *engineNet) waitHeight(height uint64, limit time.Duration) {
	s.t.Helper()
	deadline := time.Now().Add(limit)
	for _, n := range s.nodes {
		for n.chain.CurrentBlock().NumberU64() < height {
			if time.Now().After(deadline) {
				for _, n := range s.nodes {
					s.t.Logf("node %d is at height %d", n.id, n.chain.CurrentBlock().NumberU64())
				}
				s.t.Fatalf("height %d was not reached within %v", height, limit)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	for number := uint64(1); number <= height; number++ {
		want := s.nodes[0].chain.blocks[number]
		for _, n := range s.nodes {
			require.Equal(s.t, want.Hash(), n.chain.blocks[number].Hash(), "node %d, height %d", n.id, number)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for view, hashes := range s.proposals {
		require.Len(s.t, hashes, 1, "two proposals in one view: %s", view)
	}
}

// round returns the round in which the block of height was decided.
func (s *engineNet) round(height uint64) uint64 {
	round, err := istanbul.NewSealerImpl(nil).Round(s.nodes[0].chain.blocks[height].Header())
	require.NoError(s.t, err)
	return uint64(round)
}

// TestEngineNetwork runs networks of this engine and of both engines, before, at and
// after the Permissionless fork, through failures of the first round. Then it expects
// two more blocks.
func TestEngineNetwork(t *testing.T) {
	const timeout = roundTimeout * time.Millisecond
	errStore := errors.New("store failed")

	for _, tc := range []struct {
		name  string
		setup func(s *engineNet)
		round uint64 // the round that decides height 2, checked if its proposer runs this engine
	}{
		{name: "no failure"},
		{
			name: "proposal lost",
			setup: func(s *engineNet) {
				s.drop = func(m netMessage) bool { return m.code == bft.MsgPreprepare && m.seq == 2 && m.round == 0 }
			},
			round: 1,
		},
		{
			// Every node prepares the block and locks it, but none can commit it.
			name: "commits lost",
			setup: func(s *engineNet) {
				s.drop = func(m netMessage) bool { return m.code == bft.MsgCommit && m.seq == 2 && m.round == 0 }
			},
			round: 1,
		},
		{
			// Only node 0 sees the PREPARE quorum. Its lock must decide the value of
			// the next proposer, which never saw it.
			name: "split lock",
			setup: func(s *engineNet) {
				s.drop = func(m netMessage) bool {
					return m.seq == 2 && m.round == 0 && (m.code == bft.MsgCommit || m.code == bft.MsgPrepare && m.to != 0)
				}
			},
			round: 1,
		},
		{
			// The decided block cannot be stored anywhere at first.
			name: "store fails once",
			setup: func(s *engineNet) {
				for _, n := range s.nodes {
					failed := false
					n.store = func(block *types.Block) error {
						if block.NumberU64() == 2 && !failed {
							failed = true
							return errStore
						}
						return nil
					}
				}
			},
			round: 1,
		},
		{
			// The decided block is bad, so another one must be decided.
			name: "decided block is bad",
			setup: func(s *engineNet) {
				for _, n := range s.nodes {
					n.store = func(block *types.Block) error {
						if block.NumberU64() == 2 && block.Header().Rewardbase == s.addrs[s.proposer(2, 0)] {
							n.chain.bad[block.Hash()] = true
							return errStore
						}
						return nil
					}
				}
			},
			round: 1,
		},
		{
			// The first proposer has its block only in the second round, whose
			// proposer builds another one.
			name: "slow build",
			setup: func(s *engineNet) {
				s.nodes[s.proposer(2, 0)].build = func(number uint64) error {
					if number == 2 {
						time.Sleep(timeout + time.Second)
					}
					return nil
				}
			},
			round: 1,
		},
	} {
		for _, fork := range []struct {
			name string
			cfg  *params.ChainConfig
		}{
			{"before fork", legacyConfig()},
			{"fork at 3", &params.ChainConfig{PermissionlessCompatibleBlock: big.NewInt(3)}},
			{"after fork", permissionlessConfig()},
		} {
			for _, engines := range []string{"kkkk", "kiki", "ikik", "kkkikik"} {
				t.Run(tc.name+"/"+fork.name+"/"+engines, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						s := newEngineNet(t, fork.cfg, engines)
						if tc.setup != nil {
							tc.setup(s)
						}
						s.start()
						defer s.stop()
						s.waitHeight(2, 3*timeout)
						if engines[s.proposer(2, tc.round)] == 'k' {
							require.Equal(t, tc.round, s.round(2))
						}
						s.waitHeight(4, 3*timeout)
					})
				})
			}
		}
	}
}

// The proposer of a round has no block, because its build failed. The next round
// decides the height.
func TestEngineProposerWithoutBlock(t *testing.T) {
	for _, engines := range []string{"kkkk", "iiki"} {
		t.Run(engines, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newEngineNet(t, permissionlessConfig(), engines)
				s.drop = func(m netMessage) bool { return m.code == bft.MsgPreprepare && m.seq == 2 && m.round == 0 }
				proposer := s.nodes[s.proposer(2, 1)]
				failed := false
				proposer.build = func(number uint64) error {
					if number == 2 && !failed {
						failed = true
						return errors.New("build failed")
					}
					return nil
				}
				s.start()
				defer s.stop()
				s.waitHeight(2, 8*roundTimeout*time.Millisecond)
				require.True(t, failed)
				require.Equal(t, uint64(2), s.round(2))
				s.waitHeight(4, 3*roundTimeout*time.Millisecond)
			})
		})
	}
}

// The proposer restarts its engine while its worker executes the block. The old build
// ends without a block, and the new one is proposed in the same round.
func TestEngineRestartDuringBuild(t *testing.T) {
	for _, engines := range []string{"kkkk", "ikii"} {
		t.Run(engines, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newEngineNet(t, permissionlessConfig(), engines)
				n := s.nodes[s.proposer(2, 0)]
				builds := make(chan struct{}, 10)
				n.build = func(number uint64) error {
					if number == 2 {
						builds <- struct{}{}
						time.Sleep(3 * time.Second)
					}
					return nil
				}
				s.start()
				defer s.stop()
				<-builds
				require.NoError(t, n.engine.Stop())
				time.Sleep(time.Second)
				require.NoError(t, n.engine.Start(n.chain, &netExecutor{node: n}))
				<-builds
				s.waitHeight(2, roundTimeout*time.Millisecond)
				require.Zero(t, s.round(2))
				require.Equal(t, s.addrs[n.id], s.nodes[0].chain.blocks[2].Header().Rewardbase)
				s.waitHeight(4, 3*roundTimeout*time.Millisecond)
				require.Empty(t, builds)
			})
		})
	}
}

// The proposer restarts its engine after it has sent a proposal that is not decided,
// and builds another block. It must not propose that block in the same round.
func TestEngineRestartAfterProposal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newEngineNet(t, permissionlessConfig(), "ikik")
		n := s.nodes[s.proposer(2, 0)]
		require.True(t, n.kaiabft)
		proposed := make(chan struct{}, 1)
		s.drop = func(m netMessage) bool {
			if m.seq != 2 || m.round != 0 {
				return false
			}
			if m.code == bft.MsgPreprepare {
				select {
				case proposed <- struct{}{}:
				default:
				}
			}
			return m.code == bft.MsgCommit
		}
		s.start()
		defer s.stop()
		<-proposed
		require.NoError(t, n.engine.Stop())
		time.Sleep(2 * time.Second)
		require.NoError(t, n.engine.Start(n.chain, &netExecutor{node: n}))
		s.waitHeight(4, 4*roundTimeout*time.Millisecond)
		require.EqualValues(t, 1, s.round(2))
	})
}
