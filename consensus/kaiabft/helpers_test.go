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
	"crypto/ecdsa"
	"math/big"
	"os"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/kaiachain/kaia/blockchain"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus"
	"github.com/kaiachain/kaia/consensus/bft"
	"github.com/kaiachain/kaia/consensus/istanbul"
	"github.com/kaiachain/kaia/crypto"
	gov_mock "github.com/kaiachain/kaia/kaiax/gov/mock"
	"github.com/kaiachain/kaia/kaiax/valset"
	valset_mock "github.com/kaiachain/kaia/kaiax/valset/mock"
	"github.com/kaiachain/kaia/params"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	// types.NewBlock derives the tx root through the process-global DeriveSha.
	blockchain.InitDeriveSha(params.TestChainConfig)
	// As on a node, the block hash leaves out the round and the committed seals.
	types.SetHeaderHashFn(istanbul.NewSealerImpl(nil).HeaderHash)
	os.Exit(m.Run())
}

// fakeChain serves the consensus.ChainReader calls these tests reach. Any other
// call panics through the nil embedded interface, which makes an unexpected
// dependency visible.
type fakeChain struct {
	consensus.ChainReader
	cfg     *params.ChainConfig
	headers map[common.Hash]*types.Header
	current *types.Block
	// header, when set, is a header head apart from the block head (current).
	header *types.Header

	badBlocks bool  // HasBadBlock reports every block as bad
	headerErr error // returned by ValidateProposalHeader
}

func (c *fakeChain) Config() *params.ChainConfig { return c.cfg }

func (c *fakeChain) HasBadBlock(common.Hash) bool { return c.badBlocks }

func (c *fakeChain) ValidateProposalHeader(*types.Header) error { return c.headerErr }

func (c *fakeChain) GetHeader(hash common.Hash, _ uint64) *types.Header { return c.headers[hash] }

func (c *fakeChain) CurrentBlock() *types.Block { return c.current }

func (c *fakeChain) CurrentHeader() *types.Header {
	if c.header != nil {
		return c.header
	}
	return c.current.Header()
}

func permissionlessConfig() *params.ChainConfig {
	return &params.ChainConfig{PermissionlessCompatibleBlock: big.NewInt(0)}
}

func legacyConfig() *params.ChainConfig {
	return &params.ChainConfig{}
}

func newTestBackend(t *testing.T, chain consensus.ChainReader) (*backend, *ecdsa.PrivateKey) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	b := New(&Opts{
		Timeout:    1000,
		PrivateKey: key,
		NodeType:   common.CONSENSUSNODE,
		Sealer:     istanbul.NewSealerImpl(key),
	}).(*backend)
	b.chain = chain
	return b, key
}

// useValidators makes validators the council and the committee of every height and
// round, and proposer the proposer.
func useValidators(t *testing.T, b *backend, proposer common.Address, validators ...common.Address) {
	ctrl := gomock.NewController(t)
	valsetModule := valset_mock.NewMockValsetModule(ctrl)
	valsetModule.EXPECT().GetCouncil(gomock.Any()).Return(validators, nil).AnyTimes()
	valsetModule.EXPECT().GetDemotedValidators(gomock.Any()).Return(nil, nil).AnyTimes()
	valsetModule.EXPECT().GetCommittee(gomock.Any(), gomock.Any()).Return(validators, nil).AnyTimes()
	valsetModule.EXPECT().GetProposer(gomock.Any(), gomock.Any()).Return(proposer, nil).AnyTimes()
	b.RegisterKaiaxModules(gov_mock.NewMockGovModule(ctrl), valsetModule)
}

func newEmptyBlock(number int64, parent common.Hash) *types.Block {
	return types.NewBlock(&types.Header{Number: big.NewInt(number), ParentHash: parent, Time: big.NewInt(0)}, nil, nil)
}

// newTestMachine returns a machine in the Preprepared state at (seq, round)
// with block accepted. Thresholds are out of reach so handlers never move the
// state during a test.
func newTestMachine(b *backend, seq, round int64, block *types.Block, committee []common.Address) *machine {
	m := newMachine(b)
	m.sequence = big.NewInt(seq)
	m.round = big.NewInt(round)
	m.state = statePreprepared
	if block != nil {
		m.preprepare = &bft.Preprepare{View: m.currentView(), Proposal: block}
	}
	m.qualified = valset.NewAddressSet(committee)
	m.committee = valset.NewAddressSet(committee)
	m.prepares = newMessageSet(m.qualified)
	m.commits = newMessageSet(m.qualified)
	m.requiredMessageCount = len(committee) + 1
	return m
}

func mustEncode(t *testing.T, v any) []byte {
	enc, err := bft.Encode(v)
	require.NoError(t, err)
	return enc
}

func sealOver(t *testing.T, key *ecdsa.PrivateKey, preimage []byte) []byte {
	sig, err := crypto.Sign(crypto.Keccak256(preimage), key)
	require.NoError(t, err)
	return sig
}

func recovers(preimage, seal []byte, want common.Address) bool {
	got, err := bft.GetSignatureAddress(preimage, seal)
	return err == nil && got == want
}

// captureMessages drains the backend's self-delivered messages so a test can
// see what the machine broadcast.
func captureMessages(b *backend) (<-chan messageEvent, func()) {
	sub := b.eventMux.Subscribe(messageEvent{})
	out := make(chan messageEvent, 16)
	go func() {
		for ev := range sub.Chan() {
			if me, ok := ev.Data.(messageEvent); ok {
				out <- me
			}
		}
	}()
	return out, sub.Unsubscribe
}

func expectNoMessage(t *testing.T, msgs <-chan messageEvent) {
	select {
	case ev := <-msgs:
		t.Fatalf("unexpected broadcast: %x", ev.Payload)
	case <-time.After(200 * time.Millisecond):
	}
}

// recvMessage returns the next broadcast of b, decoded as b itself decodes a
// message of that height.
func recvMessage(t *testing.T, b *backend, msgs <-chan messageEvent) *wireMessage {
	select {
	case ev := <-msgs:
		var msg wireMessage
		require.NoError(t, msg.FromPayloadForFork(ev.Payload, b.isPermissionlessAt, nil))
		return &msg
	case <-time.After(10 * time.Second):
		t.Fatal("no broadcast")
		return nil
	}
}

func subjectMsg(t *testing.T, code uint64, src common.Address, seq, round int64) *wireMessage {
	sub := &bft.Subject{View: &bft.View{Sequence: big.NewInt(seq), Round: big.NewInt(round)}}
	return &wireMessage{Code: code, Msg: mustEncode(t, sub), Address: src}
}

// newIstanbulBlock returns an empty block of b, whose header has the istanbul extra
// data, so that a round and committed seals can be written to it.
func newIstanbulBlock(t *testing.T, b *backend, number int64, parent common.Hash) *types.Block {
	header := &types.Header{Number: big.NewInt(number), ParentHash: parent, Time: big.NewInt(0)}
	require.NoError(t, b.sealer.WriteValidators(header, []common.Address{b.address}))
	seal, err := b.sealer.MakeAuthorSeal(header)
	require.NoError(t, err)
	require.NoError(t, b.sealer.WriteAuthorSeal(header, seal))
	return types.NewBlock(header, nil, nil)
}

// runMachine runs the event loop of m without starting a round. The returned
// function stops the loop and waits for it.
func runMachine(m *machine) (stop func()) {
	m.events = m.b.eventMux.Subscribe(requestEvent{}, messageEvent{}, backlogEvent{})
	m.timeoutSub = m.b.eventMux.Subscribe(timeoutEvent{})
	m.chainHead = m.b.eventMux.Subscribe(chainHeadEvent{})
	m.wg.Add(1)
	go m.runLoop()
	return m.stop
}
