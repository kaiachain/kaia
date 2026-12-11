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
	"time"

	"github.com/golang/mock/gomock"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus"
	"github.com/kaiachain/kaia/consensus/bft"
	"github.com/kaiachain/kaia/consensus/mocks"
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

// node/cn calls SetChain then SignalPeerRegistrable. SetChain must only assign
// the chain (istanbul parity); peers become registrable on the explicit signal.
func TestDevParity_SetChainThenSignalPeerRegistrable(t *testing.T) {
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

// Peer type validation follows the CN peer allowlist, not the council.
func TestDevParity_ValidatePeerTypeUsesCNPeers(t *testing.T) {
	ctrl := gomock.NewController(t)
	head := newEmptyBlock(5, common.Hash{})
	b, _ := newTestBackend(t, &fakeChain{cfg: permissionlessConfig(), current: head})
	b.signalPeerRegistrable()
	member := common.HexToAddress("0x00000000000000000000000000000000000000a1")
	councilOnly := common.HexToAddress("0x00000000000000000000000000000000000000a2")

	mValset := valset_mock.NewMockValsetModule(ctrl)
	mValset.EXPECT().GetCouncil(gomock.Any()).Return([]common.Address{member, councilOnly}, nil).AnyTimes()
	mValset.EXPECT().GetCNPeers(uint64(6)).Return([]common.Address{member}, nil).Times(2)
	b.valsetModule = mValset
	assert.NoError(t, b.ValidatePeerType(member))
	assert.Error(t, b.ValidatePeerType(councilOnly), "a council member outside the CN peer list is rejected")

	mValset.EXPECT().GetCNPeers(uint64(6)).Return(nil, nil)
	assert.NoError(t, b.ValidatePeerType(councilOnly), "a nil CN peer list disables the filter")
}

// The CN peer list is read for the block after the lower of the
// header head and the block head, whichever of the two is ahead.
func TestDevParity_ValidatePeerTypeReadsAtLowerHead(t *testing.T) {
	member := common.HexToAddress("0x00000000000000000000000000000000000000a1")
	other := common.HexToAddress("0x00000000000000000000000000000000000000a2")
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
			b.signalPeerRegistrable()

			mValset := valset_mock.NewMockValsetModule(ctrl)
			mValset.EXPECT().GetCNPeers(tc.read).Return([]common.Address{member}, nil).Times(2)
			b.valsetModule = mValset
			assert.NoError(t, b.ValidatePeerType(member))
			assert.Error(t, b.ValidatePeerType(other), "an address outside the CN peer list is rejected")

			mValset.EXPECT().GetCNPeers(tc.read).Return(nil, nil)
			assert.NoError(t, b.ValidatePeerType(other), "a nil CN peer list disables the filter")
		})
	}
}

// A validator outside the qualified set does not execute or seal.
func TestDevParity_SubmitTransactionsSkipsNonQualified(t *testing.T) {
	ctrl := gomock.NewController(t)
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	other := common.HexToAddress("0x00000000000000000000000000000000000000ee")
	mValset := valset_mock.NewMockValsetModule(ctrl)
	mValset.EXPECT().GetQualifiedValidators(uint64(3)).Return([]common.Address{other}, nil)
	b.valsetModule = mValset
	b.executor = mocks.NewMockExecutor(ctrl) // no calls expected
	b.currentView.Store(&bft.View{Sequence: big.NewInt(99), Round: big.NewInt(0)})

	resultCh := b.SubmitTransactions(nil, nil, &types.Header{Number: big.NewInt(3)}, nil)
	select {
	case res := <-resultCh:
		assert.Nil(t, res)
	case <-time.After(2 * time.Second):
		t.Fatal("SubmitTransactions did not return")
	}
}

// NewChainHead does not take coreMu, so a coreMu holder waiting on
// the worker loop cannot deadlock with it.
func TestDevParity_NewChainHeadDoesNotTakeCoreMu(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	b.coreStarted.Store(true)
	b.coreMu.Lock()
	defer b.coreMu.Unlock()
	done := make(chan error, 1)
	go func() { done <- b.NewChainHead() }()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("NewChainHead blocked on coreMu")
	}
}

// An inbound consensus message is posted synchronously and outside
// coreMu, so a stalled consumer applies backpressure to the peer.
func TestDevParity_HandleMsgAppliesBackpressureOutsideCoreMu(t *testing.T) {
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
	deadline := time.After(time.Second)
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
	case <-time.After(time.Second):
		t.Fatal("the event was not posted")
	}
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("HandleMsg did not return after the event was consumed")
	}
}
