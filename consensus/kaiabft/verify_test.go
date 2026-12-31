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
	"crypto/sha256"
	"math/big"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/holiman/uint256"
	"github.com/kaiachain/kaia/blockchain"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/blockchain/vm"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus"
	"github.com/kaiachain/kaia/consensus/istanbul"
	"github.com/kaiachain/kaia/crypto/kzg4844"
	valset_mock "github.com/kaiachain/kaia/kaiax/valset/mock"
	"github.com/kaiachain/kaia/params"
	"github.com/kaiachain/kaia/storage/database"
	"github.com/stretchr/testify/require"
)

// Once validators accept a proposal exactly at the Osaka size limit, the
// importer must still accept its body after the commit certificate is added.
func TestProposalSizeLimitBeforeAndAfterCommit(t *testing.T) {
	config := params.TestKaiaConfig("osaka")
	b, _ := newTestBackend(t, &fakeChain{cfg: config})
	db := database.NewMemoryDBManager()
	defer db.Close()
	genesis := (&blockchain.Genesis{Config: config}).MustCommit(db)
	defer blockchain.InitDeriveSha(params.TestChainConfig)
	chain, err := blockchain.NewBlockChain(db, nil, config, b.sealer, vm.Config{})
	require.NoError(t, err)
	defer chain.Stop()

	header := &types.Header{Number: big.NewInt(1), Time: big.NewInt(1), ParentHash: genesis.Hash()}
	require.NoError(t, b.sealer.WriteValidators(header, []common.Address{b.address}))
	proposal := func(payloadSize int) *types.Block {
		tx := types.NewTransaction(0, common.Address{1}, common.Big0, params.TxGas, common.Big1, make([]byte, payloadSize))
		block := types.NewBlock(header, []*types.Transaction{tx}, nil)
		h := block.Header()
		seal, err := b.sealer.MakeAuthorSeal(h)
		require.NoError(t, err)
		require.NoError(t, b.sealer.WriteAuthorSeal(h, seal))
		return block.WithSeal(h)
	}

	// At this payload length the RLP length prefixes are constant. Measure
	// their overhead once so the fixture stays exact as header fields evolve.
	payload := params.MaxBlockSize - 1024
	payload += params.MaxBlockSize - int(proposal(payload).Size())
	for _, size := range []int{params.MaxBlockSize, params.MaxBlockSize + 1} {
		block := proposal(payload + size - params.MaxBlockSize)
		require.Equal(t, uint64(size), uint64(block.Size()))
		h := block.Header()
		seal, err := b.sealer.MakeCommittedSeal(h)
		require.NoError(t, err)
		require.NoError(t, b.sealer.WriteCommittedSeals(h, [][]byte{seal}))
		committed := block.WithSeal(h)
		require.Greater(t, uint64(committed.Size()), uint64(params.MaxBlockSize))
		if size == params.MaxBlockSize {
			require.NoError(t, b.verifyBody(block))
			require.NoError(t, chain.Validator().ValidateBody(committed))
		} else {
			require.ErrorIs(t, b.verifyBody(block), blockchain.ErrBlockOversized)
			require.ErrorIs(t, chain.Validator().ValidateBody(committed), blockchain.ErrBlockOversized)
		}
	}
}

// newBlobTx returns a blob transaction with n blobs and a valid sidecar.
func newBlobTx(t *testing.T, n int) *types.Transaction {
	var blob kzg4844.Blob
	commitment, err := kzg4844.BlobToCommitment(&blob)
	require.NoError(t, err)
	proofs, err := kzg4844.ComputeCellProofs(&blob)
	require.NoError(t, err)
	data := &types.TxInternalDataEthereumBlob{
		ChainID: uint256.NewInt(1), GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(1), BlobFeeCap: uint256.NewInt(1),
		GasLimit: 21000, V: big.NewInt(0), R: big.NewInt(1), S: big.NewInt(1),
		Sidecar: &types.BlobTxSidecar{Version: types.BlobSidecarVersion1},
	}
	for range n {
		data.Sidecar.Blobs = append(data.Sidecar.Blobs, blob)
		data.Sidecar.Commitments = append(data.Sidecar.Commitments, commitment)
		data.Sidecar.Proofs = append(data.Sidecar.Proofs, proofs...)
		data.BlobHashes = append(data.BlobHashes, kzg4844.CalcBlobHashV1(sha256.New(), &commitment))
	}
	return types.NewTx(data)
}

// Each body rule is checked on both sides of its limit.
func TestVerifyBodyRuleLimits(t *testing.T) {
	legacyTx := func(gasPrice int64, payload int) *types.Transaction {
		return types.NewTransaction(0, common.Address{1}, common.Big0, params.TxGas, big.NewInt(gasPrice), make([]byte, payload))
	}
	blobGas := func(blobs uint64) *uint64 {
		gas := blobs * params.BlobTxBlobGasPerBlob
		return &gas
	}
	header := func(edit func(h *types.Header)) *types.Header {
		h := &types.Header{Number: big.NewInt(1), Time: big.NewInt(0)}
		if edit != nil {
			edit(h)
		}
		return h
	}
	wrongTxRoot := func(block *types.Block) *types.Block {
		h := block.Header()
		h.TxHash = common.Hash{1}
		return block.WithSeal(h)
	}
	twoBlobs := []*types.Transaction{newBlobTx(t, 2)}
	twoBlobGas := header(func(h *types.Header) { h.BlobGasUsed = blobGas(2) })
	withoutSidecar := []*types.Transaction{twoBlobs[0].WithoutBlobTxSidecar()}
	otherSidecar := []*types.Transaction{twoBlobs[0].WithBlobTxSidecar(newBlobTx(t, 1).BlobTxSidecar())}

	for _, tc := range []struct {
		name  string
		block *types.Block
		ok    bool
	}{
		{"matching transaction root", types.NewBlock(header(nil), []*types.Transaction{legacyTx(1, 0)}, nil), true},
		{"wrong transaction root", wrongTxRoot(types.NewBlock(header(nil), []*types.Transaction{legacyTx(1, 0)}, nil)), false},
		{"gas price equal to the base fee", types.NewBlock(header(func(h *types.Header) { h.BaseFee = big.NewInt(10) }), []*types.Transaction{legacyTx(10, 0)}, nil), true},
		{"gas price below the base fee", types.NewBlock(header(func(h *types.Header) { h.BaseFee = big.NewInt(10) }), []*types.Transaction{legacyTx(9, 0)}, nil), false},
		{"blob gas of the blobs", types.NewBlock(twoBlobGas, twoBlobs, nil), true},
		{"blobs without their sidecar", types.NewBlock(twoBlobGas, withoutSidecar, nil), false},
		{"blobs with the sidecar of another transaction", types.NewBlock(twoBlobGas, otherSidecar, nil), false},
		{"blob gas of fewer blobs", types.NewBlock(header(func(h *types.Header) { h.BlobGasUsed = blobGas(1) }), twoBlobs, nil), false},
		{"blob gas of more blobs", types.NewBlock(header(func(h *types.Header) { h.BlobGasUsed = blobGas(3) }), twoBlobs, nil), false},
		{"blobs without blob gas", types.NewBlock(header(nil), twoBlobs, nil), false},
		{"large block before Osaka", types.NewBlock(header(nil), []*types.Transaction{legacyTx(1, params.MaxBlockSize)}, nil), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
			_, err := b.verify(tc.block)
			if tc.ok {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

// After the Permissionless fork a proposal must not carry committed seals.
func TestVerifyRefusesProposalWithCommittedSeals(t *testing.T) {
	for _, tc := range []struct {
		cfg     *params.ChainConfig
		wantErr error
	}{{legacyConfig(), nil}, {permissionlessConfig(), consensus.ErrInvalidCommittedSeals}} {
		b, _ := newTestBackend(t, &fakeChain{cfg: tc.cfg})
		block := newIstanbulBlock(t, b, 1, common.Hash{1})
		_, err := b.verify(block)
		require.NoError(t, err)

		header := block.Header()
		require.NoError(t, b.sealer.WriteCommittedSeals(header, [][]byte{make([]byte, istanbul.IstanbulExtraSeal)}))
		sealed := block.WithSeal(header)
		require.Equal(t, block.Hash(), sealed.Hash())
		_, err = b.verify(sealed)
		require.ErrorIs(t, err, tc.wantErr)
	}
}

// A block that already failed on this node is refused.
func TestVerifyRefusesBadBlock(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig(), badBlocks: true})
	_, err := b.verify(newEmptyBlock(1, common.Hash{1}))
	require.ErrorIs(t, err, blockchain.ErrBlacklistedHash)
}

// The check of a proposal from the near future is scheduled again for the time of the
// block. Any other header error starts a round change.
func TestFutureProposalSchedulesRetry(t *testing.T) {
	for _, tc := range []struct {
		err   error
		round int64
	}{{consensus.ErrFutureBlock, 0}, {consensus.ErrUnauthorized, 1}} {
		b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig(), current: newEmptyBlock(9, common.Hash{1}), headerErr: tc.err})
		valsetModule := valset_mock.NewMockValsetModule(gomock.NewController(t))
		valsetModule.EXPECT().GetProposer(gomock.Any(), gomock.Any()).Return(common.Address{}, nil).AnyTimes()
		b.valsetModule = valsetModule
		proposer := common.Address{0xaa}
		m := newTestMachine(b, 10, 0, nil, []common.Address{b.address, proposer})
		m.state, m.proposer = stateAcceptRequest, proposer
		retries := b.eventMux.Subscribe(backlogEvent{})

		block := types.NewBlock(&types.Header{Number: big.NewInt(10), Time: big.NewInt(time.Now().Unix())}, nil, nil)
		require.ErrorIs(t, m.handlePreprepare(preprepareMsg(t, 10, 0, m, block), proposer), tc.err)
		require.Equal(t, tc.round, m.round.Int64())
		if tc.err == consensus.ErrFutureBlock {
			later := &types.Header{Number: big.NewInt(10), Time: big.NewInt(time.Now().Unix() + 60)}
			wait, err := b.verify(types.NewBlock(later, nil, nil))
			require.ErrorIs(t, err, tc.err)
			require.InDelta(t, time.Minute, wait, float64(5*time.Second))
			select {
			case ev := <-retries.Chan():
				require.Equal(t, proposer, ev.Data.(backlogEvent).src)
			case <-time.After(3 * time.Second):
				t.Fatal("no retry was scheduled")
			}
		}
		m.stopTimer()
		retries.Unsubscribe()
	}
}

// pausedChain holds a header check until the test releases it.
type pausedChain struct {
	*fakeChain
	entered, release chan struct{}
}

func (c *pausedChain) ValidateProposalHeader(*types.Header) error {
	close(c.entered)
	<-c.release
	return consensus.ErrFutureBlock
}

// A proposal can be under check while the engine stops. The retry it schedules
// must not outlive the event loop.
func TestStopLeavesNoTimerBehind(t *testing.T) {
	chain := &pausedChain{&fakeChain{cfg: legacyConfig()}, make(chan struct{}), make(chan struct{})}
	b, _ := newTestBackend(t, chain)
	m := newTestMachine(b, 1, 0, nil, []common.Address{b.address})
	m.state = stateAcceptRequest
	m.proposer = b.address

	header := &types.Header{Number: big.NewInt(1), Time: big.NewInt(time.Now().Unix() + 3600)}
	msg := preprepareMsg(t, 1, 0, m, types.NewBlock(header, nil, nil))
	stop := runMachine(m)
	require.NoError(t, b.eventMux.Post(backlogEvent{src: b.address, msg: msg}))
	<-chain.entered

	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	// The first subscription to close shows that stop has begun.
	require.Eventually(t, m.events.Closed, 2*time.Second, time.Millisecond)
	close(chain.release)
	<-stopped
	require.Nil(t, m.futurePreprepareTimer)
}
