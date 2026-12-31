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
	"testing/synctest"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus"
	"github.com/kaiachain/kaia/consensus/bft"
	"github.com/kaiachain/kaia/consensus/mocks"
	gov_mock "github.com/kaiachain/kaia/kaiax/gov/mock"
	valset_mock "github.com/kaiachain/kaia/kaiax/valset/mock"
	"github.com/kaiachain/kaia/networks/p2p"
	"github.com/kaiachain/kaia/rlp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// node/cn wires a non-mining engine (non-CN node type or --worker.disable)
// through chainAwareConsensusEngine instead of Start.
var _ interface {
	SetChain(consensus.ChainReader)
	SignalPeerRegistrable()
} = (*backend)(nil)

// SetChain only sets the chain. Peers become registrable with SignalPeerRegistrable.
func TestSetChainThenSignalPeerRegistrable(t *testing.T) {
	ctrl := gomock.NewController(t)
	b, _ := newTestBackend(t, nil)
	require.Nil(t, b.chain)

	head := newEmptyBlock(5, common.Hash{})
	chain := &fakeChain{cfg: permissionlessConfig(), current: head}
	b.SetChain(chain)
	assert.Same(t, chain, b.chain, "SetChain assigns the chain reader")
	select {
	case <-b.chainInitCh:
		t.Fatal("SetChain must not make peers registrable on its own")
	default:
	}

	b.SignalPeerRegistrable()
	b.SignalPeerRegistrable() // idempotent
	select {
	case <-b.chainInitCh:
	default:
		t.Fatal("SignalPeerRegistrable must unblock ValidatePeerType")
	}

	member := common.HexToAddress("0x00000000000000000000000000000000000000a1")
	mValset := valset_mock.NewMockValsetModule(ctrl)
	mValset.EXPECT().GetCNPeers(uint64(6)).Return([]common.Address{member}, nil)
	b.valsetModule = mValset
	assert.NoError(t, b.ValidatePeerType(member), "ValidatePeerType uses the injected chain without Start")
}

// Peers are checked against the CN peer list, not the council. The list is read for
// the block after the lower of the header head and the block head.
func TestValidatePeerType(t *testing.T) {
	member := common.HexToAddress("0x00000000000000000000000000000000000000a1")
	councilOnly := common.HexToAddress("0x00000000000000000000000000000000000000a2")
	for _, tc := range []struct {
		name          string
		header, block int64
		read          uint64
	}{
		{"header ahead, after an unclean stop", 9, 5, 6},
		{"block ahead, during an insert", 4, 5, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			b, _ := newTestBackend(t, &fakeChain{
				cfg:     permissionlessConfig(),
				current: newEmptyBlock(tc.block, common.Hash{}),
				header:  &types.Header{Number: big.NewInt(tc.header)},
			})
			b.SignalPeerRegistrable()

			mValset := valset_mock.NewMockValsetModule(ctrl)
			mValset.EXPECT().GetCouncil(gomock.Any()).Return([]common.Address{member, councilOnly}, nil).AnyTimes()
			mValset.EXPECT().GetCNPeers(tc.read).Return([]common.Address{member}, nil).Times(2)
			b.valsetModule = mValset
			assert.NoError(t, b.ValidatePeerType(member))
			assert.Error(t, b.ValidatePeerType(councilOnly), "a council member outside the CN peer list is rejected")

			mValset.EXPECT().GetCNPeers(tc.read).Return(nil, nil)
			assert.NoError(t, b.ValidatePeerType(councilOnly), "a nil CN peer list disables the filter")

			mValset.EXPECT().GetCNPeers(tc.read).Return(nil, errNoModule)
			assert.Error(t, b.ValidatePeerType(member), "no peer is accepted if the list cannot be read")
		})
	}
}

type registeredValidators struct {
	consensus.Broadcaster
	validators []p2p.PeerTypeValidator
}

func (r *registeredValidators) RegisterValidator(_ common.ConnType, validator p2p.PeerTypeValidator) {
	r.validators = append(r.validators, validator)
}

// Only a consensus node checks its peers against the CN peer list.
func TestSetBroadcasterRegistersValidator(t *testing.T) {
	for nodeType, want := range map[common.ConnType]int{common.CONSENSUSNODE: 1, common.ENDPOINTNODE: 0} {
		b, _ := newTestBackend(t, nil)
		b.nodetype = nodeType
		var registered registeredValidators
		b.SetBroadcaster(&registered)
		require.Len(t, registered.validators, want)
	}
}

// Only the proposer of the current round builds a block, or the one of round 0 if the
// state machine has not reached the height yet.
func TestSubmitTransactionsOnlyAsProposer(t *testing.T) {
	other := common.HexToAddress("0x00000000000000000000000000000000000000ee")
	for name, view := range map[string]*bft.View{
		"this height":     {Sequence: big.NewInt(3), Round: big.NewInt(1)},
		"previous height": {Sequence: big.NewInt(2), Round: big.NewInt(1)},
	} {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
			mValset := valset_mock.NewMockValsetModule(ctrl)
			mValset.EXPECT().GetProposer(uint64(3), view.Sequence.Uint64()-2).Return(other, nil)
			b.valsetModule = mValset
			b.run = &run{executor: mocks.NewMockExecutor(ctrl)} // no calls expected
			b.currentView.Store(view)
			require.Nil(t, <-b.SubmitTransactions(nil, nil, &types.Header{Number: big.NewInt(3)}, nil))
		})
	}
}

// A validator outside the qualified set does not execute or seal.
func TestSubmitTransactionsSkipsNonQualified(t *testing.T) {
	ctrl := gomock.NewController(t)
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	other := common.HexToAddress("0x00000000000000000000000000000000000000ee")
	mValset := valset_mock.NewMockValsetModule(ctrl)
	mValset.EXPECT().GetProposer(uint64(3), uint64(0)).Return(b.address, nil)
	mValset.EXPECT().GetQualifiedValidators(uint64(3)).Return([]common.Address{other}, nil)
	b.valsetModule = mValset
	b.run = &run{executor: mocks.NewMockExecutor(ctrl)} // no calls expected
	b.currentView.Store(&bft.View{Sequence: big.NewInt(99), Round: big.NewInt(0)})

	resultCh := b.SubmitTransactions(nil, nil, &types.Header{Number: big.NewInt(3)}, nil)
	select {
	case res := <-resultCh:
		assert.Nil(t, res)
	case <-time.After(10 * time.Second):
		t.Fatal("SubmitTransactions did not return")
	}
}

// NewChainHead does not take coreMu, so a coreMu holder waiting on
// the worker loop cannot deadlock with it.
func TestNewChainHeadDoesNotTakeCoreMu(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	b.coreStarted.Store(true)
	b.coreMu.Lock()
	defer b.coreMu.Unlock()
	done := make(chan error, 1)
	go func() { done <- b.NewChainHead() }()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("NewChainHead blocked on coreMu")
	}
}

// An inbound consensus message is posted synchronously and outside
// coreMu, so a stalled consumer applies backpressure to the peer.
func TestHandleMsgAppliesBackpressureOutsideCoreMu(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	b.coreStarted.Store(true)
	sub := b.eventMux.Subscribe(messageEvent{})
	defer sub.Unsubscribe()

	data := &bft.ConsensusMsg{Payload: []byte("backpressure test")}
	size, payload, err := rlp.EncodeToReader(data)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		_, err := b.HandleMsg(common.HexToAddress("0x01"), p2p.Msg{Code: consensus.ConsensusMsgCode, Size: uint32(size), Payload: payload})
		done <- err
	}()

	hash := bft.RLPHash(data.Payload)
	deadline := time.After(10 * time.Second)
	for {
		known := false
		if b.coreMu.TryLock() {
			_, known = b.knownMessages.Get(hash)
			b.coreMu.Unlock()
		}
		if known {
			break
		}
		select {
		case <-deadline:
			t.Fatal("HandleMsg did not prepare the event or still holds coreMu")
		case <-time.After(time.Millisecond):
		}
	}
	select {
	case err := <-done:
		t.Fatalf("HandleMsg returned before the event was consumed: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	require.True(t, b.coreMu.TryLock(), "HandleMsg must not hold coreMu while blocked")
	b.coreMu.Unlock()

	select {
	case <-sub.Chan():
	case <-time.After(10 * time.Second):
		t.Fatal("the event was not posted")
	}
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("HandleMsg did not return after the event was consumed")
	}
}

// NewChainHead is refused until Start returns. A block that is stored before that is
// found once the engine has started.
func TestChainHeadDuringStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		chain := &fakeChain{cfg: legacyConfig(), current: newEmptyBlock(0, common.Hash{})}
		b, _ := newTestBackend(t, chain)
		validators := []common.Address{b.address}
		mValset := valset_mock.NewMockValsetModule(ctrl)
		stored := false
		mValset.EXPECT().GetCouncil(gomock.Any()).DoAndReturn(func(uint64) ([]common.Address, error) {
			if !stored {
				stored = true
				chain.current = newIstanbulBlock(t, b, 1, common.Hash{})
				require.ErrorIs(t, b.NewChainHead(), errStoppedEngine)
			}
			return validators, nil
		}).AnyTimes()
		mValset.EXPECT().GetDemotedValidators(gomock.Any()).Return(nil, nil).AnyTimes()
		mValset.EXPECT().GetCommittee(gomock.Any(), gomock.Any()).Return(validators, nil).AnyTimes()
		mValset.EXPECT().GetProposer(gomock.Any(), gomock.Any()).Return(b.address, nil).AnyTimes()
		b.RegisterKaiaxModules(gov_mock.NewMockGovModule(ctrl), mValset)

		require.NoError(t, b.Start(chain, nil))
		synctest.Wait()
		require.Equal(t, uint64(2), b.currentView.Load().(*bft.View).Sequence.Uint64())
		require.ErrorIs(t, b.Start(chain, nil), errStartedEngine)
		require.NoError(t, b.Stop())
		require.ErrorIs(t, b.Stop(), errStoppedEngine)
	})
}
