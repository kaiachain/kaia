// Modifications Copyright 2024 The Kaia Authors
// Modifications Copyright 2018 The klaytn Authors
// Copyright 2015 The go-ethereum Authors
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
// This file is derived from core/tx_pool_test.go (2018/06/04).
// Modified and improved for the klaytn development.
// Modified and improved for the Kaia development.

package blockchain

import (
	"crypto/ecdsa"
	crand "crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/big"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/kaiachain/kaia/blockchain/state"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/blockchain/types/accountkey"
	"github.com/kaiachain/kaia/blockchain/vm"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/crypto"
	"github.com/kaiachain/kaia/crypto/kzg4844"
	"github.com/kaiachain/kaia/event"
	"github.com/kaiachain/kaia/fork"
	"github.com/kaiachain/kaia/kaiax/gov"
	"github.com/kaiachain/kaia/kerrors"
	"github.com/kaiachain/kaia/params"
	"github.com/kaiachain/kaia/rlp"
	"github.com/kaiachain/kaia/storage/database"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testTxPoolConfig is a transaction pool configuration without stateful disk
// sideeffects used during testing.
var testTxPoolConfig TxPoolConfig

type dummyGovModule struct {
	chainConfig *params.ChainConfig
}

func (m *dummyGovModule) GetParamSet(blockNum uint64) gov.ParamSet {
	return gov.ParamSet{
		UnitPrice:         m.chainConfig.UnitPrice,
		LowerBoundBaseFee: m.chainConfig.Governance.KIP71.LowerBoundBaseFee,
		UpperBoundBaseFee: m.chainConfig.Governance.KIP71.UpperBoundBaseFee,
	}
}

func init() {
	testTxPoolConfig = DefaultTxPoolConfig
	testTxPoolConfig.Journal = ""
	testTxPoolConfig.PreCommitReset = true

	fork.SetHardForkBlockNumberConfig(params.TestChainConfig.Copy())
	InitDeriveSha(params.TestChainConfig.Copy())
}

type testBlockChain struct {
	statedb            *state.StateDB
	gasLimit           uint64
	chainHeadFeed      *event.Feed
	chainPreCommitFeed event.Feed
	head               atomic.Pointer[types.Block]
	txMap              map[common.Hash]*types.Transaction

	// blocks, when set, is what GetBlock knows; a block missing from it is a
	// block the chain did not store. A sync.Map, because the pool loop reads
	// it while a test adds blocks.
	blocks *sync.Map

	// onSubscribeHead, when set, runs when the pool subscribes to head events:
	// after NewTxPool has reset the pool, before its event loop starts.
	onSubscribeHead func()
	// stateReads counts StateAt calls, one per reset that reads the head state.
	stateReads atomic.Int64

	// stateByRoot, when set, holds the states of blocks by state root; StateAt
	// returns a copy. Any other root gets statedb.
	stateByRoot *sync.Map

	failedStateRoot  common.Hash
	stateReadFailed  chan struct{}
	txLookupBlockNum uint64
	txLookupIndex    uint64
}

func (pool *TxPool) SetBaseFee(baseFee *big.Int) {
	pool.gasPrice = baseFee
}

func (bc *testBlockChain) CurrentBlock() *types.Block {
	if head := bc.head.Load(); head != nil {
		return head
	}
	return types.NewBlock(&types.Header{Number: big.NewInt(0)}, nil, nil)
}

func (bc *testBlockChain) GetBlock(hash common.Hash, number uint64) *types.Block {
	if bc.blocks != nil {
		if block, ok := bc.blocks.Load(hash); ok {
			return block.(*types.Block)
		}
		return nil
	}
	return bc.CurrentBlock()
}

func (bc *testBlockChain) StateAt(root common.Hash) (*state.StateDB, error) {
	bc.stateReads.Add(1)
	if bc.stateReadFailed != nil && root == bc.failedStateRoot {
		bc.stateReadFailed <- struct{}{}
		return nil, errors.New("state unavailable")
	}
	if bc.stateByRoot != nil {
		if statedb, ok := bc.stateByRoot.Load(root); ok {
			return statedb.(*state.StateDB).Copy(), nil
		}
	}
	return bc.statedb, nil
}

func (bc *testBlockChain) GetTxAndLookupInfo(hash common.Hash) (*types.Transaction, common.Hash, uint64, uint64) {
	if bc.txMap == nil {
		return nil, common.Hash{}, 0, 0
	}
	tx, ok := bc.txMap[hash]
	if !ok {
		return nil, common.Hash{}, 0, 0
	}
	return tx, common.Hash{}, bc.txLookupBlockNum, bc.txLookupIndex
}

func (bc *testBlockChain) addTransaction(tx *types.Transaction) {
	if bc.txMap == nil {
		bc.txMap = make(map[common.Hash]*types.Transaction)
	}
	bc.txMap[tx.Hash()] = tx
}

func (bc *testBlockChain) SubscribeChainHeadEvent(ch chan<- ChainHeadEvent) event.Subscription {
	if bc.onSubscribeHead != nil {
		bc.onSubscribeHead()
	}
	return bc.chainHeadFeed.Subscribe(ch)
}

func (bc *testBlockChain) SubscribeChainPreCommitEvent(ch chan<- ChainPreCommitEvent) event.Subscription {
	return bc.chainPreCommitFeed.Subscribe(ch)
}

func transaction(nonce uint64, gaslimit uint64, key *ecdsa.PrivateKey) *types.Transaction {
	return pricedTransaction(nonce, gaslimit, big.NewInt(1), key)
}

func pricedTransaction(nonce uint64, gaslimit uint64, gasprice *big.Int, key *ecdsa.PrivateKey) *types.Transaction {
	tx, _ := types.SignTx(types.NewTransaction(nonce, common.HexToAddress("0xAAAA"), big.NewInt(100), gaslimit, gasprice, nil),
		types.LatestSignerForChainID(params.TestChainConfig.ChainID), key)
	return tx
}

func pricedDataTransaction(nonce uint64, gaslimit uint64, gasprice *big.Int, key *ecdsa.PrivateKey, bytes uint64) *types.Transaction {
	data := make([]byte, bytes)
	crand.Read(data)

	tx, _ := types.SignTx(types.NewTransaction(nonce, common.HexToAddress("0xAAAA"), big.NewInt(0), gaslimit, gasprice, data),
		types.LatestSignerForChainID(params.TestChainConfig.ChainID), key)
	return tx
}

func dynamicFeeTx(nonce uint64, gaslimit uint64, gasFee *big.Int, tip *big.Int, key *ecdsa.PrivateKey) *types.Transaction {
	dynamicTx := types.NewTx(&types.TxInternalDataEthereumDynamicFee{
		ChainID:      params.TestChainConfig.ChainID,
		AccountNonce: nonce,
		GasTipCap:    tip,
		GasFeeCap:    gasFee,
		GasLimit:     gaslimit,
		Recipient:    &common.Address{},
		Amount:       big.NewInt(100),
		Payload:      nil,
		AccessList:   nil,
	})

	signedTx, _ := types.SignTx(dynamicTx, types.LatestSignerForChainID(params.TestChainConfig.ChainID), key)
	return signedTx
}

type unsignedAuth struct {
	nonce uint64
	key   *ecdsa.PrivateKey
}

func setCodeTx(nonce uint64, key *ecdsa.PrivateKey, unsigned []unsignedAuth) *types.Transaction {
	return pricedSetCodeTx(nonce, 250000, big.NewInt(1000), big.NewInt(1), key, unsigned)
}

func pricedSetCodeTx(nonce uint64, gaslimit uint64, gasFee, tip *big.Int, key *ecdsa.PrivateKey, unsigned []unsignedAuth) *types.Transaction {
	authList := make([]types.SetCodeAuthorization, 0, len(unsigned))
	for _, u := range unsigned {
		auth, _ := types.SignSetCode(u.key, types.SetCodeAuthorization{
			ChainID: *uint256.MustFromBig(params.TestChainConfig.ChainID),
			Address: common.Address{0x42},
			Nonce:   u.nonce,
		})
		authList = append(authList, auth)
	}
	setCodeTx := types.NewTx(&types.TxInternalDataEthereumSetCode{
		ChainID:           uint256.MustFromBig(params.TestChainConfig.ChainID),
		AccountNonce:      nonce,
		GasTipCap:         tip,
		GasFeeCap:         gasFee,
		GasLimit:          gaslimit,
		Recipient:         common.Address{},
		Amount:            big.NewInt(100),
		Payload:           nil,
		AccessList:        nil,
		AuthorizationList: authList,
	})
	signedTx, _ := types.SignTx(setCodeTx, types.LatestSignerForChainID(params.TestChainConfig.ChainID), key)
	return signedTx
}

func cancelTx(nonce uint64, gasLimit uint64, gasPrice *big.Int, from common.Address, key *ecdsa.PrivateKey) *types.Transaction {
	d, err := types.NewTxInternalDataWithMap(types.TxTypeCancel, map[types.TxValueKeyType]interface{}{
		types.TxValueKeyNonce:    nonce,
		types.TxValueKeyGasLimit: gasLimit,
		types.TxValueKeyGasPrice: gasPrice,
		types.TxValueKeyFrom:     from,
	})
	if err != nil {
		// Since we do not have testing.T here, call panic() instead of t.Fatal().
		panic(err)
	}
	cancelTx := types.NewTx(d)
	signedTx, _ := types.SignTx(cancelTx, types.LatestSignerForChainID(params.TestChainConfig.ChainID), key)
	return signedTx
}

// blobTransaction creates a valid BlobTransaction with the given parameters.
// If modifySidecar is provided, it can modify the sidecar before signing.
func blobTransaction(nonce uint64, gasLimit uint64, gasFeeCap, gasTipCap, blobFeeCap *big.Int, key *ecdsa.PrivateKey, numBlobs int, modifySidecar func(*types.BlobTxSidecar)) *types.Transaction {
	blobs := make([]kzg4844.Blob, numBlobs)
	commitments := make([]kzg4844.Commitment, numBlobs)
	proofs := make([]kzg4844.Proof, 0, numBlobs*kzg4844.CellProofsPerBlob)
	blobHashes := make([]common.Hash, numBlobs)

	hasher := sha256.New()
	for i := range numBlobs {
		// Create an empty blob (all zeros)
		blob := kzg4844.Blob{}
		// Optionally fill with some data for testing
		if i > 0 {
			blob[0] = byte(i)
		}

		commitment, err := kzg4844.BlobToCommitment(&blob)
		if err != nil {
			panic(fmt.Sprintf("failed to create blob commitment: %v", err))
		}

		cellProofs, err := kzg4844.ComputeCellProofs(&blob)
		if err != nil {
			panic(fmt.Sprintf("failed to compute cell proofs: %v", err))
		}

		blobs[i] = blob
		commitments[i] = commitment
		proofs = append(proofs, cellProofs...)
		blobHashes[i] = kzg4844.CalcBlobHashV1(hasher, &commitment)
	}

	sidecar := &types.BlobTxSidecar{
		Version:     types.BlobSidecarVersion1,
		Blobs:       blobs,
		Commitments: commitments,
		Proofs:      proofs,
	}

	if modifySidecar != nil {
		modifySidecar(sidecar)
	}

	values := map[types.TxValueKeyType]interface{}{
		types.TxValueKeyNonce:      nonce,
		types.TxValueKeyTo:         common.HexToAddress("0xAAAA"),
		types.TxValueKeyAmount:     big.NewInt(0),
		types.TxValueKeyData:       []byte{0x11, 0x22},
		types.TxValueKeyGasLimit:   gasLimit,
		types.TxValueKeyGasFeeCap:  gasFeeCap,
		types.TxValueKeyGasTipCap:  gasTipCap,
		types.TxValueKeyBlobFeeCap: blobFeeCap,
		types.TxValueKeyBlobHashes: blobHashes,
		types.TxValueKeySidecar:    sidecar,
		types.TxValueKeyAccessList: types.AccessList{},
		types.TxValueKeyChainID:    params.TestChainConfig.ChainID,
	}

	tx, err := types.NewTransactionWithMap(types.TxTypeEthereumBlob, values)
	if err != nil {
		panic(fmt.Sprintf("failed to create blob transaction: %v", err))
	}

	signedTx, err := types.SignTx(tx, types.LatestSignerForChainID(params.TestChainConfig.ChainID), key)
	if err != nil {
		panic(fmt.Sprintf("failed to sign blob transaction: %v", err))
	}

	return signedTx
}

func feeDelegatedTx(nonce uint64, gaslimit uint64, gasPrice *big.Int, amount *big.Int, senderPrvKey *ecdsa.PrivateKey, feePayerPrvKey *ecdsa.PrivateKey) *types.Transaction {
	delegatedTx := types.NewTx(&types.TxInternalDataFeeDelegatedValueTransfer{
		AccountNonce: nonce,
		Price:        gasPrice,
		GasLimit:     gaslimit,
		Recipient:    common.Address{},
		Amount:       amount,
		From:         crypto.PubkeyToAddress(senderPrvKey.PublicKey),
		FeePayer:     crypto.PubkeyToAddress(feePayerPrvKey.PublicKey),
	})

	types.SignTxAsFeePayer(delegatedTx, types.LatestSignerForChainID(params.TestChainConfig.ChainID), feePayerPrvKey)
	signedTx, _ := types.SignTx(delegatedTx, types.LatestSignerForChainID(params.TestChainConfig.ChainID), senderPrvKey)
	return signedTx
}

func feeDelegatedWithRatioTx(nonce uint64, gaslimit uint64, gasPrice *big.Int, amount *big.Int, senderPrvKey *ecdsa.PrivateKey, feePayerPrvKey *ecdsa.PrivateKey, ratio types.FeeRatio) *types.Transaction {
	delegatedTx := types.NewTx(&types.TxInternalDataFeeDelegatedValueTransferWithRatio{
		AccountNonce: nonce,
		Price:        gasPrice,
		GasLimit:     gaslimit,
		Recipient:    common.Address{},
		Amount:       amount,
		From:         crypto.PubkeyToAddress(senderPrvKey.PublicKey),
		FeePayer:     crypto.PubkeyToAddress(feePayerPrvKey.PublicKey),
		FeeRatio:     ratio,
	})

	types.SignTxAsFeePayer(delegatedTx, types.LatestSignerForChainID(params.TestChainConfig.ChainID), feePayerPrvKey)
	signedTx, _ := types.SignTx(delegatedTx, types.LatestSignerForChainID(params.TestChainConfig.ChainID), senderPrvKey)
	return signedTx
}

func signaturesWithLength(sig *types.TxSignature, length int) types.TxSignatures {
	sigs := make(types.TxSignatures, length)
	for i := range sigs {
		sigs[i] = sig
	}
	return sigs
}

func setupTxPool() (*TxPool, *ecdsa.PrivateKey) {
	return setupTxPoolWithConfig(params.TestChainConfig)
}

func setupTxPoolWithConfig(config *params.ChainConfig) (*TxPool, *ecdsa.PrivateKey) {
	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	blockchain := &testBlockChain{
		statedb:       statedb,
		gasLimit:      10000000,
		chainHeadFeed: new(event.Feed),
		txMap:         make(map[common.Hash]*types.Transaction),
	}

	key, _ := crypto.GenerateKey()
	statedb.SetBalance(crypto.PubkeyToAddress(key.PublicKey), new(big.Int).SetUint64(params.KAIA))
	pool := NewTxPool(testTxPoolConfig, config, blockchain, &dummyGovModule{chainConfig: config})

	return pool, key
}

// senderCountingSigner counts the recoveries of senders and fee payers.
type senderCountingSigner struct {
	types.Signer
	recovered atomic.Int64
}

func (s *senderCountingSigner) Sender(tx *types.Transaction) (common.Address, error) {
	s.recovered.Add(1)
	return s.Signer.Sender(tx)
}

func (s *senderCountingSigner) SenderPubkey(tx *types.Transaction) ([]*ecdsa.PublicKey, error) {
	s.recovered.Add(1)
	return s.Signer.SenderPubkey(tx)
}

func (s *senderCountingSigner) SenderFeePayer(tx *types.Transaction) ([]*ecdsa.PublicKey, error) {
	s.recovered.Add(1)
	return s.Signer.SenderFeePayer(tx)
}

func TestTxPoolRejectsOversizedSignatureLists(t *testing.T) {
	pool, senderKey := setupTxPool()
	defer pool.Stop()

	feePayerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	maxSignatures := int(accountkey.MaxNumKeysForMultiSig)

	senderTx := feeDelegatedTx(0, 21000, big.NewInt(1), big.NewInt(0), senderKey, feePayerKey)
	senderTx.SetSignature(signaturesWithLength(senderTx.RawSignatureValues()[0], maxSignatures+1))
	signer := &senderCountingSigner{Signer: pool.signer}
	pool.signer = signer
	require.ErrorIs(t, pool.AddRemote(senderTx), kerrors.ErrMaxKeysExceed)
	require.Zero(t, signer.recovered.Load())

	feePayerTx := feeDelegatedTx(1, 21000, big.NewInt(1), big.NewInt(0), senderKey, feePayerKey)
	feePayerSignatures, err := feePayerTx.GetFeePayerSignatures()
	require.NoError(t, err)
	require.NoError(t, feePayerTx.SetFeePayerSignatures(signaturesWithLength(feePayerSignatures[0], maxSignatures+1)))
	require.ErrorIs(t, pool.AddRemote(feePayerTx), kerrors.ErrMaxKeysExceed)
	require.Zero(t, pool.all.Count())
}

func TestHandleTxMsgDefersSenderRecovery(t *testing.T) {
	original := senderCacher
	blocked := &txSenderCacher{threads: 1, tasks: make(chan *txSenderCacherRequest, 1)}
	blocked.tasks <- &txSenderCacherRequest{}
	senderCacher = blocked
	defer func() { senderCacher = original }()

	pool := &TxPool{txMsgCh: make(chan types.Transactions, 1)}
	done := make(chan struct{})
	go func() {
		pool.HandleTxMsg(types.Transactions{nil})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		<-blocked.tasks
		<-done
		t.Fatal("HandleTxMsg performed sender recovery before queueing")
	}
}

// captureSenderRecovery replaces the global senderCacher with one that has no
// workers, so the caller can list exactly which transactions were queued for
// ecrecover. The buffer is large enough that recover never blocks here. Must
// not be used from parallel tests: senderCacher is process-global.
func captureSenderRecovery(t *testing.T) (queued func() []*types.Transaction) {
	original := senderCacher
	capture := &txSenderCacher{threads: 1, tasks: make(chan *txSenderCacherRequest, 64)}
	senderCacher = capture
	t.Cleanup(func() { senderCacher = original })

	return func() []*types.Transaction {
		var txs []*types.Transaction
		for {
			select {
			case task := <-capture.tasks:
				for i := 0; i < len(task.txs); i += task.inc {
					txs = append(txs, task.txs[i])
				}
			default:
				return txs
			}
		}
	}
}

// TestTxPoolRejectsOversizedSignatureListsBatch covers the batch ingress path
// (AddRemotes -> addTxs -> recoverSenders), which must apply the same
// signature-list bound as the single-tx path: oversized sender or fee-payer
// lists are rejected without being queued for sender recovery, and a valid
// transaction in the same batch is still recovered and admitted.
func TestTxPoolRejectsOversizedSignatureListsBatch(t *testing.T) {
	queued := captureSenderRecovery(t)

	pool, senderKey := setupTxPool()
	defer pool.Stop()

	feePayerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	testAddBalance(pool, crypto.PubkeyToAddress(feePayerKey.PublicKey), big.NewInt(params.KAIA))
	maxSignatures := int(accountkey.MaxNumKeysForMultiSig)

	senderTx := feeDelegatedTx(0, 21000, big.NewInt(1), big.NewInt(0), senderKey, feePayerKey)
	require.NoError(t, senderTx.SetSignature(signaturesWithLength(senderTx.RawSignatureValues()[0], maxSignatures+1)))

	feePayerTx := feeDelegatedTx(1, 21000, big.NewInt(1), big.NewInt(0), senderKey, feePayerKey)
	feePayerSignatures, err := feePayerTx.GetFeePayerSignatures()
	require.NoError(t, err)
	require.NoError(t, feePayerTx.SetFeePayerSignatures(signaturesWithLength(feePayerSignatures[0], maxSignatures+1)))

	validTx := feeDelegatedTx(0, 40000, big.NewInt(1), big.NewInt(0), senderKey, feePayerKey)

	require.Empty(t, queued(), "no recovery expected before the batch")

	errs := pool.AddRemotes([]*types.Transaction{senderTx, feePayerTx, validTx})
	require.Len(t, errs, 3)
	require.ErrorIs(t, errs[0], kerrors.ErrMaxKeysExceed)
	require.ErrorIs(t, errs[1], kerrors.ErrMaxKeysExceed)
	require.NoError(t, errs[2])
	require.Equal(t, 1, pool.all.Count())
	require.NotNil(t, pool.Get(validTx.Hash()))

	batch := queued()
	recovered := make([]common.Hash, len(batch))
	for i, tx := range batch {
		recovered[i] = tx.Hash()
	}
	assert.NotContains(t, recovered, senderTx.Hash(), "oversized sender list was queued for ecrecover")
	assert.NotContains(t, recovered, feePayerTx.Hash(), "oversized fee-payer list was queued for ecrecover")
	assert.Equal(t, []common.Hash{validTx.Hash()}, recovered, "valid tx must still be queued for recovery")
}

func setupTxPoolWithBlobStorage(t *testing.T) (*TxPool, *testBlockChain, *ecdsa.PrivateKey, string) {
	tmpDir := t.TempDir()
	config := testTxPoolConfig
	config.BlobStorageConfig = &BlobStorageConfig{
		BaseDir:   filepath.Join(tmpDir, "blob"),
		Retention: 21 * 24 * time.Hour,
	}

	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	blockchain := &testBlockChain{
		statedb:       statedb,
		gasLimit:      10000000,
		chainHeadFeed: new(event.Feed),
		txMap:         make(map[common.Hash]*types.Transaction),
	}

	key, _ := crypto.GenerateKey()
	statedb.SetBalance(crypto.PubkeyToAddress(key.PublicKey), new(big.Int).SetUint64(params.KAIA))
	pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})

	return pool, blockchain, key, tmpDir
}

// validateTxPoolInternals checks various consistency invariants within the pool.
func validateTxPoolInternals(pool *TxPool) error {
	pool.mu.RLock()
	defer pool.mu.RUnlock()

	// Ensure the total transaction set is consistent with pending + queued
	pending, queued := pool.stats()
	if total := pool.all.Count(); total != pending+queued {
		return fmt.Errorf("total transaction count %d != %d pending + %d queued", total, pending, queued)
	}
	if priced := pool.priced.items.Len() - pool.priced.stales; priced != pending+queued {
		return fmt.Errorf("total priced transaction count %d != %d pending + %d queued", priced, pending, queued)
	}
	// Ensure the next nonce to assign is the correct one
	for addr, txs := range pool.pending {
		// Find the last transaction
		var last uint64
		for nonce := range txs.txs.items {
			if last < nonce {
				last = nonce
			}
		}
		if nonce := pool.getPendingNonce(addr); nonce != last+1 {
			return fmt.Errorf("pending nonce mismatch: have %v, want %v", nonce, last+1)
		}
	}
	// Ensure all auths in pool are tracked
	for _, tx := range pool.all.txs {
		for _, addr := range tx.SetCodeAuthorities() {
			list := pool.all.auths[addr]
			if i := slices.Index(list, tx.Hash()); i < 0 {
				return fmt.Errorf("authority not tracked: addr %s, tx %s", addr, tx.Hash())
			}
		}
	}
	// Ensure all auths in pool have an associated tx.
	for addr, hashes := range pool.all.auths {
		for _, hash := range hashes {
			if _, ok := pool.all.txs[hash]; !ok {
				return fmt.Errorf("dangling authority, missing originating tx: addr %s, hash %s", addr, hash.Hex())
			}
		}
	}
	return nil
}

// validateEvents checks that the correct number of transaction addition events
// were fired on the pool's event feed.
func validateEvents(events chan NewTxsEvent, count int) error {
	var received []*types.Transaction

	for len(received) < count {
		select {
		case ev := <-events:
			received = append(received, ev.Txs...)
		case <-time.After(time.Second):
			return fmt.Errorf("event #%d not fired", len(received))
		}
	}
	if len(received) > count {
		return fmt.Errorf("more than %d events fired: %v", count, received[count:])
	}
	select {
	case ev := <-events:
		return fmt.Errorf("more than %d events fired: %v", count, ev.Txs)

	case <-time.After(50 * time.Millisecond):
		// This branch should be "default", but it's a data race between goroutines,
		// reading the event channel and pushing into it, so better wait a bit ensuring
		// really nothing gets injected.
	}
	return nil
}

func deriveSender(tx *types.Transaction) (common.Address, error) {
	signer := types.LatestSignerForChainID(params.TestChainConfig.ChainID)
	return types.Sender(signer, tx)
}

type testChain struct {
	*testBlockChain
	address common.Address
	trigger *bool
}

// testChain.State() is used multiple times to reset the pending state.
// when simulate is true it will create a state that indicates
// that tx0 and tx1 are included in the chain.
func (c *testChain) State() (*state.StateDB, error) {
	// delay "state change" by one. The tx pool fetches the
	// state multiple times and by delaying it a bit we simulate
	// a state change between those fetches.
	stdb := c.statedb
	if *c.trigger {
		c.statedb, _ = state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
		// simulate that the new head block included tx0 and tx1
		c.statedb.SetNonce(c.address, 2)
		c.statedb.SetBalance(c.address, new(big.Int).SetUint64(params.KAIA))
		*c.trigger = false
	}
	return stdb, nil
}

// This test simulates a scenario where a new block is imported during a
// state reset and tests whether the pending state is in sync with the
// block head event that initiated the resetState().
func TestStateChangeDuringTransactionPoolReset(t *testing.T) {
	t.Parallel()

	var (
		key, _     = crypto.GenerateKey()
		address    = crypto.PubkeyToAddress(key.PublicKey)
		statedb, _ = state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
		trigger    = false
	)

	// setup pool with 2 transaction in it
	statedb.SetBalance(address, new(big.Int).SetUint64(params.KAIA))
	blockchain := &testChain{&testBlockChain{statedb: statedb, gasLimit: 1000000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}, address, &trigger}

	tx0 := transaction(0, 100000, key)
	tx1 := transaction(1, 100000, key)

	pool := NewTxPool(testTxPoolConfig, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})
	defer pool.Stop()

	nonce := pool.GetPendingNonce(address)
	if nonce != 0 {
		t.Fatalf("Invalid nonce, want 0, got %d", nonce)
	}

	pool.AddRemotes(types.Transactions{tx0, tx1})

	nonce = pool.GetPendingNonce(address)
	if nonce != 2 {
		t.Fatalf("Invalid nonce, want 2, got %d", nonce)
	}

	// trigger state change in the background
	trigger = true

	pool.lockedReset(nil, nil)

	_, err := pool.Pending()
	if err != nil {
		t.Fatalf("Could not fetch pending transactions: %v", err)
	}
	nonce = pool.GetPendingNonce(address)
	if nonce != 2 {
		t.Fatalf("Invalid nonce, want 2, got %d", nonce)
	}
}

func testAddBalance(pool *TxPool, addr common.Address, amount *big.Int) {
	pool.mu.Lock()
	pool.currentState.AddBalance(addr, amount)
	pool.mu.Unlock()
}

func testSetNonce(pool *TxPool, addr common.Address, nonce uint64) {
	pool.mu.Lock()
	pool.currentState.SetNonce(addr, nonce)
	pool.mu.Unlock()
}

func TestHomesteadTransaction(t *testing.T) {
	t.Parallel()
	baseFee := big.NewInt(30)

	pool, _ := setupTxPool()
	defer pool.Stop()
	pool.SetBaseFee(baseFee)

	rlpTx := common.Hex2Bytes("f87e8085174876e800830186a08080ad601f80600e600039806000f350fe60003681823780368234f58015156014578182fd5b80825250506014600cf31ba02222222222222222222222222222222222222222222222222222222222222222a02222222222222222222222222222222222222222222222222222222222222222")
	tx := new(types.Transaction)

	err := rlp.DecodeBytes(rlpTx, tx)
	assert.NoError(t, err)

	from, err := types.EIP155Signer{}.Sender(tx)
	assert.NoError(t, err)
	assert.Equal(t, "0x4c8D290a1B368ac4728d83a9e8321fC3af2b39b1", from.String())

	testAddBalance(pool, from, new(big.Int).Mul(big.NewInt(10), big.NewInt(params.KAIA)))
	err = pool.AddRemote(tx)
	assert.NoError(t, err)
}

func TestInvalidTransactions(t *testing.T) {
	t.Parallel()

	pool, _ := setupTxPool()
	defer pool.Stop()

	key, _ := crypto.GenerateKey()
	tx := transaction(0, 100, key)
	from, _ := deriveSender(tx)

	testAddBalance(pool, from, big.NewInt(1))
	if err := pool.AddRemote(tx); err != ErrInsufficientFundsFrom {
		t.Error("expected", ErrInsufficientFundsFrom, "got", err)
	}

	balance := new(big.Int).Add(tx.Value(), new(big.Int).Mul(new(big.Int).SetUint64(tx.Gas()), tx.GasPrice()))
	testAddBalance(pool, from, balance)
	if err := pool.AddRemote(tx); err != ErrIntrinsicGas {
		t.Error("expected", ErrIntrinsicGas, "got", err)
	}

	testSetNonce(pool, from, 1)
	testAddBalance(pool, from, big.NewInt(0xffffffffffffff))
	tx = transaction(0, 100000, key)
	if err := pool.AddRemote(tx); err != ErrNonceTooLow {
		t.Error("expected", ErrNonceTooLow)
	}

	tx = transaction(1, 100000, key)
	pool.SetBaseFee(big.NewInt(1000))

	// NOTE-Kaia We only accept txs with an expected gas price only
	// regardless of local or remote.
	if err := pool.AddRemote(tx); err != ErrGasPriceBelowBaseFee {
		t.Error("expected", ErrInvalidUnitPrice, "got", err)
	}
	if err := pool.AddLocal(tx); err != ErrGasPriceBelowBaseFee {
		t.Error("expected", ErrInvalidUnitPrice, "got", err)
	}

	// Test EIP-2681 nonce max value check
	testSetNonce(pool, from, 0)
	testAddBalance(pool, from, big.NewInt(0xffffffffffffff))
	tx = pricedTransaction(^uint64(0), 100000, new(big.Int).SetUint64(pool.gasPrice.Uint64()), key) // nonce = 2^64-1 (max uint64)
	if err := pool.AddRemote(tx); err != ErrNonceMax {
		t.Error("expected", ErrNonceMax, "got", err)
	}
}

func TestInvalidTransactionsMagma(t *testing.T) {
	t.Parallel()

	pool, _ := setupTxPool()
	key, _ := crypto.GenerateKey()
	pool.SetBaseFee(big.NewInt(1))
	defer pool.Stop()

	tx := transaction(0, 100, key)
	from, _ := deriveSender(tx)

	testAddBalance(pool, from, big.NewInt(1))
	if err := pool.AddRemote(tx); err != ErrInsufficientFundsFrom {
		t.Error("expected", ErrInsufficientFundsFrom, "got", err)
	}

	balance := new(big.Int).Add(tx.Value(), new(big.Int).Mul(new(big.Int).SetUint64(tx.Gas()), tx.GasPrice()))
	testAddBalance(pool, from, balance)
	if err := pool.AddRemote(tx); err != ErrIntrinsicGas {
		t.Error("expected", ErrIntrinsicGas, "got", err)
	}

	testSetNonce(pool, from, 1)
	testAddBalance(pool, from, big.NewInt(0xffffffffffffff))
	tx = transaction(0, 100000, key)
	if err := pool.AddRemote(tx); err != ErrNonceTooLow {
		t.Error("expected", ErrNonceTooLow)
	}

	tx = transaction(1, 100000, key)
	pool.SetBaseFee(big.NewInt(1000))

	// NOTE-Kaia if the gasPrice in tx is lower than txPool's
	// It should return ErrGasPriceBelowBaseFee error after magma hardfork
	if err := pool.AddRemote(tx); err != ErrGasPriceBelowBaseFee {
		t.Error("expected", ErrGasPriceBelowBaseFee, "got", err)
	}
	if err := pool.AddLocal(tx); err != ErrGasPriceBelowBaseFee {
		t.Error("expected", ErrGasPriceBelowBaseFee, "got", err)
	}
}

func genAnchorTx(nonce uint64) *types.Transaction {
	key, _ := crypto.HexToECDSA("45a915e4d060149eb4365960e6a7a45f334393093061116b197e3240065ff2d8")
	from := crypto.PubkeyToAddress(key.PublicKey)

	gasLimit := uint64(1000000)
	gasPrice := big.NewInt(1)

	data := []byte{0x11, 0x22}
	values := map[types.TxValueKeyType]interface{}{
		types.TxValueKeyNonce:        nonce,
		types.TxValueKeyFrom:         from,
		types.TxValueKeyGasLimit:     gasLimit,
		types.TxValueKeyGasPrice:     gasPrice,
		types.TxValueKeyAnchoredData: data,
	}

	tx, _ := types.NewTransactionWithMap(types.TxTypeChainDataAnchoring, values)

	signer := types.MakeSigner(params.TestChainConfig, big.NewInt(2))
	tx.Sign(signer, key)

	return tx
}

func TestAnchorTransactions(t *testing.T) {
	t.Parallel()

	pool, _ := setupTxPool()
	defer pool.Stop()

	poolAllow, _ := setupTxPool()
	poolAllow.config.AllowLocalAnchorTx = true
	defer poolAllow.Stop()

	tx1 := genAnchorTx(1)
	tx2 := genAnchorTx(2)

	from, _ := tx1.From()
	testAddBalance(pool, from, big.NewInt(10000000))
	testAddBalance(poolAllow, from, big.NewInt(10000000))

	// default txPool
	{
		err := pool.AddRemote(tx1)
		assert.NoError(t, err)

		err = pool.AddLocal(tx2)
		assert.Error(t, errNotAllowedAnchoringTx, err)
	}

	// txPool which allow locally submitted anchor txs
	{
		err := poolAllow.AddRemote(tx1)
		assert.NoError(t, err)

		err = poolAllow.AddLocal(tx2)
		assert.NoError(t, err)
	}
}

func TestTransactionQueue(t *testing.T) {
	t.Parallel()

	pool, key := setupTxPool()
	defer pool.Stop()

	tx := transaction(0, 100, key)
	from, _ := deriveSender(tx)
	testAddBalance(pool, from, big.NewInt(1000))
	pool.lockedReset(nil, nil)
	pool.enqueueTx(tx.Hash(), tx)

	pool.promoteExecutables([]common.Address{from})
	if len(pool.pending) != 1 {
		t.Error("expected valid txs to be 1 is", len(pool.pending))
	}

	tx = transaction(1, 100, key)
	from, _ = deriveSender(tx)
	testSetNonce(pool, from, 2)
	pool.enqueueTx(tx.Hash(), tx)
	pool.promoteExecutables([]common.Address{from})
	if _, ok := pool.pending[from].txs.items[tx.Nonce()]; ok {
		t.Error("expected transaction to be in tx pool")
	}

	if len(pool.queue) > 0 {
		t.Error("expected transaction queue to be empty. is", len(pool.queue))
	}

	pool, key = setupTxPool()
	defer pool.Stop()

	tx1 := transaction(0, 100, key)
	tx2 := transaction(10, 100, key)
	tx3 := transaction(11, 100, key)
	from, _ = deriveSender(tx1)
	pool.currentState.AddBalance(from, big.NewInt(1000))
	pool.lockedReset(nil, nil)

	pool.enqueueTx(tx1.Hash(), tx1)
	pool.enqueueTx(tx2.Hash(), tx2)
	pool.enqueueTx(tx3.Hash(), tx3)

	pool.promoteExecutables([]common.Address{from})

	if len(pool.pending) != 1 {
		t.Error("expected tx pool to be 1, got", len(pool.pending))
	}
	if pool.queue[from].Len() != 2 {
		t.Error("expected len(queue) == 2, got", pool.queue[from].Len())
	}
}

func TestTransactionNegativeValue(t *testing.T) {
	t.Parallel()

	pool, key := setupTxPool()
	defer pool.Stop()

	signer := types.LatestSignerForChainID(params.TestChainConfig.ChainID)
	tx, _ := types.SignTx(types.NewTransaction(0, common.Address{}, big.NewInt(-1), 100, big.NewInt(1), nil), signer, key)
	from, _ := deriveSender(tx)
	pool.currentState.AddBalance(from, big.NewInt(1))
	if err := pool.AddRemote(tx); err != ErrNegativeValue {
		t.Error("expected", ErrNegativeValue, "got", err)
	}
}

func TestTransactionChainFork(t *testing.T) {
	t.Parallel()

	pool, key := setupTxPool()
	defer pool.Stop()

	addr := crypto.PubkeyToAddress(key.PublicKey)
	resetState := func() {
		statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
		statedb.AddBalance(addr, big.NewInt(100000000000000))

		pool.chain = &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
		pool.lockedReset(nil, nil)
	}
	resetState()

	tx := transaction(0, 100000, key)
	if _, err := pool.add(tx, false); err != nil {
		t.Error("didn't expect error", err)
	}
	pool.removeTx(tx.Hash(), true)

	// reset the pool's internal state
	resetState()
	if _, err := pool.add(tx, false); err != nil {
		t.Error("didn't expect error", err)
	}
}

func TestTransactionDoubleNonce(t *testing.T) {
	t.Parallel()

	pool, key := setupTxPool()
	defer pool.Stop()

	addr := crypto.PubkeyToAddress(key.PublicKey)
	resetState := func() {
		statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
		statedb.AddBalance(addr, big.NewInt(100000000000000))

		pool.chain = &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
		pool.lockedReset(nil, nil)
	}
	resetState()

	signer := types.LatestSignerForChainID(params.TestChainConfig.ChainID)
	tx1, _ := types.SignTx(types.NewTransaction(0, common.HexToAddress("0xAAAA"), big.NewInt(100), 100000, big.NewInt(1), nil), signer, key)
	tx2, _ := types.SignTx(types.NewTransaction(0, common.HexToAddress("0xAAAA"), big.NewInt(100), 1000000, big.NewInt(1), nil), signer, key)
	tx3, _ := types.SignTx(types.NewTransaction(0, common.HexToAddress("0xAAAA"), big.NewInt(100), 1000000, big.NewInt(1), nil), signer, key)

	// NOTE-Kaia Add the first two transaction, ensure the first one stays only
	if replace, err := pool.add(tx1, false); err != nil || replace {
		t.Errorf("first transaction insert failed (%v) or reported replacement (%v)", err, replace)
	}
	if replace, err := pool.add(tx2, false); err == nil || replace {
		t.Errorf("second transaction insert failed (%v) or not reported replacement (%v)", err, replace)
	}
	pool.promoteExecutables([]common.Address{addr})
	if pool.pending[addr].Len() != 1 {
		t.Error("expected 1 pending transactions, got", pool.pending[addr].Len())
	}
	if tx := pool.pending[addr].txs.items[0]; tx.Hash() != tx1.Hash() {
		t.Errorf("transaction mismatch: have %x, want %x", tx.Hash(), tx2.Hash())
	}
	// NOTE-Kaia Add the third transaction and ensure it's not saved
	pool.add(tx3, false)
	pool.promoteExecutables([]common.Address{addr})
	if pool.pending[addr].Len() != 1 {
		t.Error("expected 1 pending transactions, got", pool.pending[addr].Len())
	}
	if tx := pool.pending[addr].txs.items[0]; tx.Hash() != tx1.Hash() {
		t.Errorf("transaction mismatch: have %x, want %x", tx.Hash(), tx2.Hash())
	}
	// Ensure the total transaction count is correct
	if pool.all.Count() != 1 {
		t.Error("expected 1 total transactions, got", pool.all.Count())
	}
}

func TestTransactionMissingNonce(t *testing.T) {
	t.Parallel()

	pool, key := setupTxPool()
	defer pool.Stop()

	addr := crypto.PubkeyToAddress(key.PublicKey)
	testAddBalance(pool, addr, big.NewInt(100000000000000))
	tx := transaction(1, 100000, key)
	if _, err := pool.add(tx, false); err != nil {
		t.Error("didn't expect error", err)
	}
	if len(pool.pending) != 0 {
		t.Error("expected 0 pending transactions, got", len(pool.pending))
	}
	if pool.queue[addr].Len() != 1 {
		t.Error("expected 1 queued transaction, got", pool.queue[addr].Len())
	}
	if pool.all.Count() != 1 {
		t.Error("expected 1 total transactions, got", pool.all.Count())
	}
}

func TestTransactionNonceRecovery(t *testing.T) {
	t.Parallel()

	const n = 10
	pool, key := setupTxPool()
	defer pool.Stop()

	addr := crypto.PubkeyToAddress(key.PublicKey)
	testSetNonce(pool, addr, n)
	testAddBalance(pool, addr, big.NewInt(100000000000000))
	pool.lockedReset(nil, nil)

	tx := transaction(n, 100000, key)
	if err := pool.AddRemote(tx); err != nil {
		t.Error(err)
	}
	// simulate some weird re-order of transactions and missing nonce(s)
	testSetNonce(pool, addr, n-1)
	pool.lockedReset(nil, nil)
	if fn := pool.GetPendingNonce(addr); fn != n-1 {
		t.Errorf("expected nonce to be %d, got %d", n-1, fn)
	}
}

// Tests that if an account runs out of funds, any pending and queued transactions
// are dropped.
func TestTransactionDropping(t *testing.T) {
	t.Parallel()

	// Create a test account and fund it
	pool, _ := setupTxPool()
	defer pool.Stop()

	key, _ := crypto.GenerateKey()
	account := crypto.PubkeyToAddress(key.PublicKey)
	testAddBalance(pool, account, big.NewInt(1000))

	// Add some pending and some queued transactions
	var (
		tx0  = transaction(0, 100, key)
		tx1  = transaction(1, 200, key)
		tx2  = transaction(2, 300, key)
		tx10 = transaction(10, 100, key)
		tx11 = transaction(11, 200, key)
		tx12 = transaction(12, 300, key)
	)
	pool.promoteTx(account, tx0.Hash(), tx0)
	pool.promoteTx(account, tx1.Hash(), tx1)
	pool.promoteTx(account, tx2.Hash(), tx2)
	pool.enqueueTx(tx10.Hash(), tx10)
	pool.enqueueTx(tx11.Hash(), tx11)
	pool.enqueueTx(tx12.Hash(), tx12)

	// Check that pre and post validations leave the pool as is
	if pool.pending[account].Len() != 3 {
		t.Errorf("pending transaction mismatch: have %d, want %d", pool.pending[account].Len(), 3)
	}
	if pool.queue[account].Len() != 3 {
		t.Errorf("queued transaction mismatch: have %d, want %d", pool.queue[account].Len(), 3)
	}
	if pool.all.Count() != 6 {
		t.Errorf("total transaction mismatch: have %d, want %d", pool.all.Count(), 6)
	}
	pool.lockedReset(nil, nil)
	if pool.pending[account].Len() != 3 {
		t.Errorf("pending transaction mismatch: have %d, want %d", pool.pending[account].Len(), 3)
	}
	if pool.queue[account].Len() != 3 {
		t.Errorf("queued transaction mismatch: have %d, want %d", pool.queue[account].Len(), 3)
	}
	if pool.all.Count() != 6 {
		t.Errorf("total transaction mismatch: have %d, want %d", pool.all.Count(), 6)
	}
	// Reduce the balance of the account, and check that invalidated transactions are dropped
	testAddBalance(pool, account, big.NewInt(-650))
	pool.lockedReset(nil, nil)

	if _, ok := pool.pending[account].txs.items[tx0.Nonce()]; !ok {
		t.Errorf("funded pending transaction missing: %v", tx0)
	}
	if _, ok := pool.pending[account].txs.items[tx1.Nonce()]; !ok {
		t.Errorf("funded pending transaction missing: %v", tx0)
	}
	if _, ok := pool.pending[account].txs.items[tx2.Nonce()]; ok {
		t.Errorf("out-of-fund pending transaction present: %v", tx1)
	}
	if _, ok := pool.queue[account].txs.items[tx10.Nonce()]; !ok {
		t.Errorf("funded queued transaction missing: %v", tx10)
	}
	if _, ok := pool.queue[account].txs.items[tx11.Nonce()]; !ok {
		t.Errorf("funded queued transaction missing: %v", tx10)
	}
	if _, ok := pool.queue[account].txs.items[tx12.Nonce()]; ok {
		t.Errorf("out-of-fund queued transaction present: %v", tx11)
	}
	if pool.all.Count() != 4 {
		t.Errorf("total transaction mismatch: have %d, want %d", pool.all.Count(), 4)
	}
}

// Tests that if a transaction is dropped from the current pending pool (e.g. out
// of fund), all consecutive (still valid, but not executable) transactions are
// postponed back into the future queue to prevent broadcasting them.
func TestTransactionPostponing(t *testing.T) {
	t.Parallel()

	// Create the pool to test the postponing with
	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}

	pool := NewTxPool(testTxPoolConfig, params.TestChainConfig.Copy(), blockchain, &dummyGovModule{chainConfig: params.TestChainConfig.Copy()})
	defer pool.Stop()

	// Create two test accounts to produce different gap profiles with
	keys := make([]*ecdsa.PrivateKey, 2)
	accs := make([]common.Address, len(keys))

	for i := range keys {
		keys[i], _ = crypto.GenerateKey()
		accs[i] = crypto.PubkeyToAddress(keys[i].PublicKey)

		testAddBalance(pool, crypto.PubkeyToAddress(keys[i].PublicKey), big.NewInt(50100))
	}
	// Add a batch consecutive pending transactions for validation
	txs := []*types.Transaction{}
	for i, key := range keys {
		for j := range 100 {
			var tx *types.Transaction
			if (i+j)%2 == 0 {
				tx = transaction(uint64(j), 25000, key)
			} else {
				tx = transaction(uint64(j), 50000, key)
			}
			txs = append(txs, tx)
		}
	}
	for i, err := range pool.AddRemotes(txs) {
		if err != nil {
			t.Fatalf("tx %d: failed to add transactions: %v", i, err)
		}
	}
	// Check that pre and post validations leave the pool as is
	if pending := pool.pending[accs[0]].Len() + pool.pending[accs[1]].Len(); pending != len(txs) {
		t.Errorf("pending transaction mismatch: have %d, want %d", pending, len(txs))
	}
	if len(pool.queue) != 0 {
		t.Errorf("queued accounts mismatch: have %d, want %d", len(pool.queue), 0)
	}
	if pool.all.Count() != len(txs) {
		t.Errorf("total transaction mismatch: have %d, want %d", pool.all.Count(), len(txs))
	}
	pool.lockedReset(nil, nil)
	if pending := pool.pending[accs[0]].Len() + pool.pending[accs[1]].Len(); pending != len(txs) {
		t.Errorf("pending transaction mismatch: have %d, want %d", pending, len(txs))
	}
	if len(pool.queue) != 0 {
		t.Errorf("queued accounts mismatch: have %d, want %d", len(pool.queue), 0)
	}
	if pool.all.Count() != len(txs) {
		t.Errorf("total transaction mismatch: have %d, want %d", pool.all.Count(), len(txs))
	}
	// Reduce the balance of the account, and check that transactions are reorganised
	for _, addr := range accs {
		testAddBalance(pool, addr, big.NewInt(-1))
	}
	pool.lockedReset(nil, nil)

	// The first account's first transaction remains valid, check that subsequent
	// ones are either filtered out, or queued up for later.
	if _, ok := pool.pending[accs[0]].txs.items[txs[0].Nonce()]; !ok {
		t.Errorf("tx %d: valid and funded transaction missing from pending pool: %v", 0, txs[0])
	}
	if _, ok := pool.queue[accs[0]].txs.items[txs[0].Nonce()]; ok {
		t.Errorf("tx %d: valid and funded transaction present in future queue: %v", 0, txs[0])
	}
	for i, tx := range txs[1:100] {
		if i%2 == 1 {
			if _, ok := pool.pending[accs[0]].txs.items[tx.Nonce()]; ok {
				t.Errorf("tx %d: valid but future transaction present in pending pool: %v", i+1, tx)
			}
			if _, ok := pool.queue[accs[0]].txs.items[tx.Nonce()]; !ok {
				t.Errorf("tx %d: valid but future transaction missing from future queue: %v", i+1, tx)
			}
		} else {
			if _, ok := pool.pending[accs[0]].txs.items[tx.Nonce()]; ok {
				t.Errorf("tx %d: out-of-fund transaction present in pending pool: %v", i+1, tx)
			}
			if _, ok := pool.queue[accs[0]].txs.items[tx.Nonce()]; ok {
				t.Errorf("tx %d: out-of-fund transaction present in future queue: %v", i+1, tx)
			}
		}
	}
	// The second account's first transaction got invalid, check that all transactions
	// are either filtered out, or queued up for later.
	if pool.pending[accs[1]] != nil {
		t.Errorf("invalidated account still has pending transactions")
	}
	for i, tx := range txs[100:] {
		if i%2 == 1 {
			if _, ok := pool.queue[accs[1]].txs.items[tx.Nonce()]; !ok {
				t.Errorf("tx %d: valid but future transaction missing from future queue: %v", 100+i, tx)
			}
		} else {
			if _, ok := pool.queue[accs[1]].txs.items[tx.Nonce()]; ok {
				t.Errorf("tx %d: out-of-fund transaction present in future queue: %v", 100+i, tx)
			}
		}
	}
	if pool.all.Count() != len(txs)/2 {
		t.Errorf("total transaction mismatch: have %d, want %d", pool.all.Count(), len(txs)/2)
	}
}

// Tests that if the transaction pool has both executable and non-executable
// transactions from an origin account, filling the nonce gap moves all queued
// ones into the pending pool.
func TestTransactionGapFilling(t *testing.T) {
	t.Parallel()

	// Create a test account and fund it
	pool, key := setupTxPool()
	defer pool.Stop()

	account := crypto.PubkeyToAddress(key.PublicKey)
	testAddBalance(pool, account, big.NewInt(1000000))

	// Keep track of transaction events to ensure all executables get announced
	events := make(chan NewTxsEvent, testTxPoolConfig.NonExecSlotsAccount+5)
	sub := pool.txFeed.Subscribe(events)
	defer sub.Unsubscribe()

	// Create a pending and a queued transaction with a nonce-gap in between
	if err := pool.AddRemote(transaction(0, 100000, key)); err != nil {
		t.Fatalf("failed to add pending transaction: %v", err)
	}
	if err := pool.AddRemote(transaction(2, 100000, key)); err != nil {
		t.Fatalf("failed to add queued transaction: %v", err)
	}
	pending, queued := pool.Stats()
	if pending != 1 {
		t.Fatalf("pending transactions mismatched: have %d, want %d", pending, 1)
	}
	if queued != 1 {
		t.Fatalf("queued transactions mismatched: have %d, want %d", queued, 1)
	}
	if err := validateEvents(events, 1); err != nil {
		t.Fatalf("original event firing failed: %v", err)
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
	// Fill the nonce gap and ensure all transactions become pending
	if err := pool.AddRemote(transaction(1, 100000, key)); err != nil {
		t.Fatalf("failed to add gapped transaction: %v", err)
	}
	pending, queued = pool.Stats()
	if pending != 3 {
		t.Fatalf("pending transactions mismatched: have %d, want %d", pending, 3)
	}
	if queued != 0 {
		t.Fatalf("queued transactions mismatched: have %d, want %d", queued, 0)
	}
	if err := validateEvents(events, 2); err != nil {
		t.Fatalf("gap-filling event firing failed: %v", err)
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
}

// Tests that if the transaction count belonging to a single account goes above
// some threshold, the higher transactions are dropped to prevent DOS attacks.
func TestTransactionQueueAccountLimiting(t *testing.T) {
	t.Parallel()

	// Create a test account and fund it
	pool, key := setupTxPool()
	defer pool.Stop()

	account := crypto.PubkeyToAddress(key.PublicKey)
	testAddBalance(pool, account, big.NewInt(1000000))

	// Keep queuing up transactions and make sure all above a limit are dropped
	for i := uint64(1); i <= testTxPoolConfig.NonExecSlotsAccount+5; i++ {
		if err := pool.AddRemote(transaction(i, 100000, key)); err != nil {
			t.Fatalf("tx %d: failed to add transaction: %v", i, err)
		}
		if len(pool.pending) != 0 {
			t.Errorf("tx %d: pending pool size mismatch: have %d, want %d", i, len(pool.pending), 0)
		}
		if i <= testTxPoolConfig.NonExecSlotsAccount {
			if pool.queue[account].Len() != int(i) {
				t.Errorf("tx %d: queue size mismatch: have %d, want %d", i, pool.queue[account].Len(), i)
			}
		} else {
			if pool.queue[account].Len() != int(testTxPoolConfig.NonExecSlotsAccount) {
				t.Errorf("tx %d: queue limit mismatch: have %d, want %d", i, pool.queue[account].Len(), testTxPoolConfig.NonExecSlotsAccount)
			}
		}
	}
	if pool.all.Count() != int(testTxPoolConfig.NonExecSlotsAccount) {
		t.Errorf("total transaction mismatch: have %d, want %d", pool.all.Count(), testTxPoolConfig.NonExecSlotsAccount)
	}
}

// Tests that if the transaction count belonging to multiple accounts go above
// some threshold, the higher transactions are dropped to prevent DOS attacks.
//
// This logic should not hold for local transactions, unless the local tracking
// mechanism is disabled.
func TestTransactionQueueGlobalLimiting(t *testing.T) {
	testTransactionQueueGlobalLimiting(t, false)
}

func TestTransactionQueueGlobalLimitingNoLocals(t *testing.T) {
	testTransactionQueueGlobalLimiting(t, true)
}

func testTransactionQueueGlobalLimiting(t *testing.T, nolocals bool) {
	t.Parallel()

	// Create the pool to test the limit enforcement with
	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}

	config := testTxPoolConfig
	config.NoLocals = nolocals
	config.NonExecSlotsAll = config.NonExecSlotsAccount*3 - 1 // reduce the queue limits to shorten test time (-1 to make it non divisible)

	pool := NewTxPool(config, params.TestChainConfig.Copy(), blockchain, &dummyGovModule{chainConfig: params.TestChainConfig.Copy()})
	defer pool.Stop()

	// Create a number of test accounts and fund them (last one will be the local)
	keys := make([]*ecdsa.PrivateKey, 5)
	for i := range keys {
		keys[i], _ = crypto.GenerateKey()
		testAddBalance(pool, crypto.PubkeyToAddress(keys[i].PublicKey), big.NewInt(1000000))
	}
	local := keys[len(keys)-1]

	// Generate and queue a batch of transactions
	nonces := make(map[common.Address]uint64)

	txs := make(types.Transactions, 0, 3*config.NonExecSlotsAll)
	for len(txs) < cap(txs) {
		key := keys[rand.Intn(len(keys)-1)] // skip adding transactions with the local account
		addr := crypto.PubkeyToAddress(key.PublicKey)

		txs = append(txs, transaction(nonces[addr]+1, 100000, key))
		nonces[addr]++
	}
	// Import the batch and verify that limits have been enforced
	pool.AddRemotes(txs)

	queued := 0
	for addr, list := range pool.queue {
		if list.Len() > int(config.NonExecSlotsAccount) {
			t.Errorf("addr %x: queued accounts overflown allowance: %d > %d", addr, list.Len(), config.NonExecSlotsAccount)
		}
		queued += list.Len()
	}
	if queued > int(config.NonExecSlotsAll) {
		t.Fatalf("total transactions overflow allowance: %d > %d", queued, config.NonExecSlotsAll)
	}
	// Generate a batch of transactions from the local account and import them
	txs = txs[:0]
	for i := uint64(0); i < 3*config.NonExecSlotsAll; i++ {
		txs = append(txs, transaction(i+1, 100000, local))
	}
	pool.AddLocals(txs)

	// If locals are disabled, the previous eviction algorithm should apply here too
	if nolocals {
		queued := 0
		for addr, list := range pool.queue {
			if list.Len() > int(config.NonExecSlotsAccount) {
				t.Errorf("addr %x: queued accounts overflown allowance: %d > %d", addr, list.Len(), config.NonExecSlotsAccount)
			}
			queued += list.Len()
		}
		if queued > int(config.NonExecSlotsAll) {
			t.Fatalf("total transactions overflow allowance: %d > %d", queued, config.NonExecSlotsAll)
		}
	} else {
		// Local exemptions are enabled: remote accounts are tail-dropped down to
		// their lowest queued tx, never deleted outright.
		localAddr := crypto.PubkeyToAddress(local.PublicKey)
		for addr, list := range pool.queue {
			if addr != localAddr && list.Len() != 1 {
				t.Errorf("remote account %x not tail-dropped to its frontier: have %d, want 1", addr, list.Len())
			}
		}
		// Also ensure no local transactions are ever dropped, even if above global limits
		if queued := pool.queue[localAddr].Len(); uint64(queued) != 3*config.NonExecSlotsAll {
			t.Fatalf("local account queued transaction count mismatch: have %v, want %v", queued, 3*config.NonExecSlotsAll)
		}
	}
}

// Tests that the queue-cap eviction drops the stalest-beat accounts' tails
// first and never removes an account's lowest queued tx or its queue entry.
func TestQueueCapEvictionStalestTailDrop(t *testing.T) {
	t.Parallel()

	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	blockchain := &testBlockChain{statedb: statedb, gasLimit: 10000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}

	config := testTxPoolConfig
	config.NonExecSlotsAccount = 8
	config.NonExecSlotsAll = 4

	pool := NewTxPool(config, params.TestChainConfig.Copy(), blockchain, &dummyGovModule{chainConfig: params.TestChainConfig.Copy()})
	defer pool.Stop()

	keyStale, _ := crypto.GenerateKey()
	keyFresh, _ := crypto.GenerateKey()
	stale := crypto.PubkeyToAddress(keyStale.PublicKey)
	fresh := crypto.PubkeyToAddress(keyFresh.PublicKey)
	testAddBalance(pool, stale, big.NewInt(10000000))
	testAddBalance(pool, fresh, big.NewInt(10000000))

	// Grow the queue past the cap through enqueueTx directly, mirroring
	// demote-driven growth that bypasses AddRemote's capacity checks.
	pool.mu.Lock()
	for nonce := uint64(1); nonce <= 4; nonce++ {
		staleTx := transaction(nonce, 100000, keyStale)
		freshTx := transaction(nonce, 100000, keyFresh)
		if _, err := pool.enqueueTx(staleTx.Hash(), staleTx); err != nil {
			pool.mu.Unlock()
			t.Fatalf("enqueue stale acct nonce %d: %v", nonce, err)
		}
		if _, err := pool.enqueueTx(freshTx.Hash(), freshTx); err != nil {
			pool.mu.Unlock()
			t.Fatalf("enqueue fresh acct nonce %d: %v", nonce, err)
		}
	}
	pool.beats[stale] = time.Now().Add(-time.Hour)
	pool.beats[fresh] = time.Now()
	pool.promoteExecutables(nil) // 8 queued > cap 4 triggers the eviction
	pool.mu.Unlock()

	if pool.queuedCount != 4 {
		t.Fatalf("queued count after eviction: have %d, want 4", pool.queuedCount)
	}
	if pool.queue[stale] == nil || pool.queue[stale].Len() != 1 {
		t.Fatalf("stale account not tail-dropped to its frontier")
	}
	if pool.queue[stale].txs.Get(1) == nil {
		t.Fatalf("stale account lost its lowest queued tx")
	}
	if pool.queue[fresh] == nil || pool.queue[fresh].Len() != 3 {
		have := 0
		if pool.queue[fresh] != nil {
			have = pool.queue[fresh].Len()
		}
		t.Fatalf("fresh account dropped before stale exhausted: have %d, want 3", have)
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
}

// Tests the missing-nonce fill at full pool: a strictly cheaper tx is refused
// without evicting the account's max queued tx, and an equal-price tx
// swap-admits and heals the account.
func TestTransactionFullPoolRefuseBeforeEvict(t *testing.T) {
	t.Parallel()

	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	blockchain := &testBlockChain{statedb: statedb, gasLimit: 10000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}

	config := testTxPoolConfig
	config.ExecSlotsAccount = 8
	config.ExecSlotsAll = 4
	config.NonExecSlotsAccount = 8
	config.NonExecSlotsAll = 4

	pool := NewTxPool(config, params.TestChainConfig.Copy(), blockchain, &dummyGovModule{chainConfig: params.TestChainConfig.Copy()})
	defer pool.Stop()

	keyA, _ := crypto.GenerateKey()
	keyB, _ := crypto.GenerateKey()
	addrB := crypto.PubkeyToAddress(keyB.PublicKey)
	testAddBalance(pool, crypto.PubkeyToAddress(keyA.PublicKey), big.NewInt(10000000))
	testAddBalance(pool, addrB, big.NewInt(10000000))

	// Account A: 4 pending (0..3). Account B: 4 queued (1..4, missing 0). Pool full.
	for nonce := uint64(0); nonce <= 3; nonce++ {
		if err := pool.AddRemote(pricedTransaction(nonce, 100000, big.NewInt(2), keyA)); err != nil {
			t.Fatalf("pending filler nonce %d: %v", nonce, err)
		}
	}
	for nonce := uint64(1); nonce <= 4; nonce++ {
		if err := pool.AddRemote(pricedTransaction(nonce, 100000, big.NewInt(2), keyB)); err != nil {
			t.Fatalf("queued filler nonce %d: %v", nonce, err)
		}
	}
	if pool.all.Count() != 8 {
		t.Fatalf("pool not full: have %d, want 8", pool.all.Count())
	}
	maxHash := pricedTransaction(4, 100000, big.NewInt(2), keyB).Hash()

	// Cheaper missing-nonce tx: refused as underpriced without collateral damage.
	if err := pool.AddRemote(pricedTransaction(0, 100000, big.NewInt(1), keyB)); err != ErrUnderpriced {
		t.Fatalf("refusal error mismatch: have %v, want %v", err, ErrUnderpriced)
	}
	if pool.all.Get(maxHash) == nil {
		t.Fatalf("max queued tx destroyed by a refused missing-nonce tx")
	}
	if pool.queue[addrB] == nil || pool.queue[addrB].Len() != 4 {
		t.Fatalf("account B queue mutated by a refused missing-nonce tx")
	}

	// Equal-price missing-nonce tx: swap-admits and heals the account.
	if err := pool.AddRemote(pricedTransaction(0, 100000, big.NewInt(2), keyB)); err != nil {
		t.Fatalf("equal-price missing-nonce tx refused: %v", err)
	}
	if pool.all.Get(maxHash) != nil {
		t.Fatalf("max queued tx should have been swapped out")
	}
	if pool.pending[addrB] == nil || pool.pending[addrB].Len() != 4 {
		have := 0
		if pool.pending[addrB] != nil {
			have = pool.pending[addrB].Len()
		}
		t.Fatalf("account B not healed: pending %d, want 4", have)
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
}

// Tests that if an account remains idle for a prolonged amount of time, any
// non-executable transactions queued up are dropped to prevent wasting resources
// on shuffling them around.
//
// This logic should not hold for local transactions, unless the local tracking
// mechanism is disabled.
func TestTransactionQueueTimeLimitingKeepLocals(t *testing.T) {
	testTransactionQueueTimeLimiting(t, false, true)
}

func TestTransactionQueueTimeLimitingNotKeepLocals(t *testing.T) {
	testTransactionQueueTimeLimiting(t, false, false)
}

func TestTransactionQueueTimeLimitingNoLocalsKeepLocals(t *testing.T) {
	testTransactionQueueTimeLimiting(t, true, true)
}

func TestTransactionQueueTimeLimitingNoLocalsNoKeepLocals(t *testing.T) {
	testTransactionQueueTimeLimiting(t, true, false)
}

func testTransactionQueueTimeLimiting(t *testing.T, nolocals, keepLocals bool) {
	// Reduce the eviction interval to a testable amount
	defer func(old time.Duration) { evictionInterval = old }(evictionInterval)
	evictionInterval = 100 * time.Millisecond

	// Create the pool to test the non-expiration enforcement
	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}

	config := testTxPoolConfig
	config.Lifetime = 500 * time.Millisecond
	config.NoLocals = nolocals
	config.KeepLocals = keepLocals

	pool := NewTxPool(config, params.TestChainConfig.Copy(), blockchain, &dummyGovModule{chainConfig: params.TestChainConfig.Copy()})
	defer pool.Stop()

	// Create two test accounts to ensure remotes expire but locals do not
	local, _ := crypto.GenerateKey()
	remote, _ := crypto.GenerateKey()

	testAddBalance(pool, crypto.PubkeyToAddress(local.PublicKey), big.NewInt(1000000000))
	testAddBalance(pool, crypto.PubkeyToAddress(remote.PublicKey), big.NewInt(1000000000))

	// Add the two transactions and ensure they both are queued up
	if err := pool.AddLocal(pricedTransaction(1, 100000, big.NewInt(1), local)); err != nil {
		t.Fatalf("failed to add local transaction: %v", err)
	}
	if err := pool.AddRemote(pricedTransaction(1, 100000, big.NewInt(1), remote)); err != nil {
		t.Fatalf("failed to add remote transaction: %v", err)
	}
	pending, queued := pool.Stats()
	if pending != 0 {
		t.Fatalf("pending transactions mismatched: have %d, want %d", pending, 0)
	}
	if queued != 2 {
		t.Fatalf("queued transactions mismatched: have %d, want %d", queued, 2)
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}

	time.Sleep(3 * evictionInterval)

	// Wait a bit for eviction, but queued transactions must remain.
	pending, queued = pool.Stats()
	assert.Equal(t, pending, 0)
	assert.Equal(t, queued, 2)

	// Wait a bit for eviction to run and clean up any leftovers, and ensure only the local remains
	time.Sleep(config.Lifetime + 200*time.Millisecond)

	pending, queued = pool.Stats()
	assert.Equal(t, pending, 0)

	if nolocals {
		assert.Equal(t, queued, 0)
	} else {
		if keepLocals {
			assert.Equal(t, queued, 1)
		} else {
			assert.Equal(t, queued, 0)
		}
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
}

// Tests that even if the transaction count belonging to a single account goes
// above some threshold, as long as the transactions are executable, they are
// accepted.
func TestTransactionPendingLimiting(t *testing.T) {
	t.Parallel()

	// Create a test account and fund it
	pool, key := setupTxPool()
	defer pool.Stop()

	account := crypto.PubkeyToAddress(key.PublicKey)
	testAddBalance(pool, account, big.NewInt(1000000))

	// Keep track of transaction events to ensure all executables get announced
	events := make(chan NewTxsEvent, testTxPoolConfig.NonExecSlotsAccount+5)
	sub := pool.txFeed.Subscribe(events)
	defer sub.Unsubscribe()

	// Keep queuing up transactions and make sure all above a limit are dropped
	for i := uint64(0); i < testTxPoolConfig.NonExecSlotsAccount+5; i++ {
		if err := pool.AddRemote(transaction(i, 100000, key)); err != nil {
			t.Fatalf("tx %d: failed to add transaction: %v", i, err)
		}
		if pool.pending[account].Len() != int(i)+1 {
			t.Errorf("tx %d: pending pool size mismatch: have %d, want %d", i, pool.pending[account].Len(), i+1)
		}
		if len(pool.queue) != 0 {
			t.Errorf("tx %d: queue size mismatch: have %d, want %d", i, pool.queue[account].Len(), 0)
		}
	}
	if pool.all.Count() != int(testTxPoolConfig.NonExecSlotsAccount+5) {
		t.Errorf("total transaction mismatch: have %d, want %d", pool.all.Count(), testTxPoolConfig.NonExecSlotsAccount+5)
	}
	if err := validateEvents(events, int(testTxPoolConfig.NonExecSlotsAccount+5)); err != nil {
		t.Fatalf("event firing failed: %v", err)
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
}

// Tests that the transaction limits are enforced the same way irrelevant whether
// the transactions are added one by one or in batches.
func TestTransactionQueueLimitingEquivalency(t *testing.T) { testTransactionLimitingEquivalency(t, 1) }

func TestTransactionPendingLimitingEquivalency(t *testing.T) {
	testTransactionLimitingEquivalency(t, 0)
}

func testTransactionLimitingEquivalency(t *testing.T, origin uint64) {
	t.Parallel()

	// Add a batch of transactions to a pool one by one
	pool1, key1 := setupTxPool()
	defer pool1.Stop()

	account1 := crypto.PubkeyToAddress(key1.PublicKey)
	testAddBalance(pool1, account1, big.NewInt(1000000))

	for i := uint64(0); i < testTxPoolConfig.NonExecSlotsAccount+5; i++ {
		if err := pool1.AddRemote(transaction(origin+i, 100000, key1)); err != nil {
			t.Fatalf("tx %d: failed to add transaction: %v", i, err)
		}
	}
	// Add a batch of transactions to a pool in one big batch
	pool2, key2 := setupTxPool()
	defer pool2.Stop()

	account2 := crypto.PubkeyToAddress(key2.PublicKey)
	testAddBalance(pool2, account2, big.NewInt(1000000))

	txs := []*types.Transaction{}
	for i := uint64(0); i < testTxPoolConfig.NonExecSlotsAccount+5; i++ {
		txs = append(txs, transaction(origin+i, 100000, key2))
	}
	pool2.AddRemotes(txs)

	// Ensure the batch optimization honors the same pool mechanics
	if len(pool1.pending) != len(pool2.pending) {
		t.Errorf("pending transaction count mismatch: one-by-one algo: %d, batch algo: %d", len(pool1.pending), len(pool2.pending))
	}
	if len(pool1.queue) != len(pool2.queue) {
		t.Errorf("queued transaction count mismatch: one-by-one algo: %d, batch algo: %d", len(pool1.queue), len(pool2.queue))
	}
	if pool1.all.Count() != pool2.all.Count() {
		t.Errorf("total transaction count mismatch: one-by-one algo %d, batch algo %d", pool1.all.Count(), pool2.all.Count())
	}
	if err := validateTxPoolInternals(pool1); err != nil {
		t.Errorf("pool 1 internal state corrupted: %v", err)
	}
	if err := validateTxPoolInternals(pool2); err != nil {
		t.Errorf("pool 2 internal state corrupted: %v", err)
	}
}

// Tests that if the transaction count belonging to multiple accounts go above
// some hard threshold, the higher transactions are dropped to prevent DOS
// attacks.
func TestTransactionPendingGlobalLimiting(t *testing.T) {
	t.Parallel()

	// Create the pool to test the limit enforcement with
	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}

	config := testTxPoolConfig
	config.ExecSlotsAll = config.ExecSlotsAccount * 10

	pool := NewTxPool(config, params.TestChainConfig.Copy(), blockchain, &dummyGovModule{chainConfig: params.TestChainConfig.Copy()})
	defer pool.Stop()

	// Create a number of test accounts and fund them
	keys := make([]*ecdsa.PrivateKey, 5)
	for i := range keys {
		keys[i], _ = crypto.GenerateKey()
		testAddBalance(pool, crypto.PubkeyToAddress(keys[i].PublicKey), big.NewInt(1000000))
	}
	// Generate and queue a batch of transactions
	nonces := make(map[common.Address]uint64)

	txs := types.Transactions{}
	for _, key := range keys {
		addr := crypto.PubkeyToAddress(key.PublicKey)
		for j := 0; j < int(config.ExecSlotsAll)/len(keys)*2; j++ {
			txs = append(txs, transaction(nonces[addr], 100000, key))
			nonces[addr]++
		}
	}
	// Import the batch and verify that limits have been enforced
	pool.AddRemotes(txs)

	pending := 0
	for _, list := range pool.pending {
		pending += list.Len()
	}
	if pending > int(config.ExecSlotsAll) {
		t.Fatalf("total pending transactions overflow allowance: %d > %d", pending, config.ExecSlotsAll)
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
}

// Test the limit on transaction size is enforced correctly.
// This test verifies every transaction having allowed size
// is added to the pool, and longer transactions are rejected.
func TestTransactionAllowedTxSize(t *testing.T) {
	t.Parallel()

	// Create a test account and fund it
	pool, key := setupTxPool()
	defer pool.Stop()

	account := crypto.PubkeyToAddress(key.PublicKey)
	pool.currentState.AddBalance(account, big.NewInt(1000000000))

	// Compute maximal data size for transactions (lower bound).
	//
	// It is assumed the fields in the transaction (except of the data) are:
	//   - nonce     <= 32 bytes
	//   - gasPrice  <= 32 bytes
	//   - gasLimit  <= 32 bytes
	//   - recipient == 20 bytes
	//   - value     <= 32 bytes
	//   - signature == 65 bytes
	// All those fields are summed up to at most 213 bytes.
	baseSize := uint64(213)
	dataSize := MaxTxDataSize - baseSize

	testcases := []struct {
		sizeOfTxData uint64 // data size of the transaction to be added
		nonce        uint64 // nonce of the transaction
		success      bool   // the expected result whether the addition is succeeded or failed
		errStr       string
	}{
		// Try adding a transaction with close to the maximum allowed size
		{dataSize, 0, true, "failed to add the transaction which size is close to the maximal"},
		// Try adding a transaction with random allowed size
		{uint64(rand.Intn(int(dataSize))), 1, true, "failed to add the transaction of random allowed size"},
		// Try adding a slightly oversize transaction
		{MaxTxDataSize, 2, false, "expected rejection on slightly oversize transaction"},
		// Try adding a transaction of random not allowed size
		{dataSize + 1 + uint64(rand.Intn(int(10*MaxTxDataSize))), 2, false, "expected rejection on oversize transaction"},
	}
	for _, tc := range testcases {
		tx := pricedDataTransaction(tc.nonce, 100000000, big.NewInt(1), key, tc.sizeOfTxData)
		err := pool.AddRemote(tx)

		// test failed
		if tc.success && err != nil || !tc.success && err == nil {
			t.Fatalf("%s. tx Size: %d. error: %v.", tc.errStr, int(tx.Size()), err)
		}
	}

	// Run some sanity checks on the pool internals
	pending, queued := pool.Stats()
	if pending != 2 {
		t.Fatalf("pending transactions mismatched: have %d, want %d", pending, 2)
	}
	if queued != 0 {
		t.Fatalf("queued transactions mismatched: have %d, want %d", queued, 0)
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
}

// Tests that if transactions start being capped, transactions are also removed from 'all'
func TestTransactionCapClearsFromAll(t *testing.T) {
	t.Parallel()

	// Create the pool to test the limit enforcement with
	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}

	config := testTxPoolConfig
	config.ExecSlotsAccount = 2
	config.NonExecSlotsAccount = 2
	config.ExecSlotsAll = 8

	pool := NewTxPool(config, params.TestChainConfig.Copy(), blockchain, &dummyGovModule{chainConfig: params.TestChainConfig.Copy()})
	defer pool.Stop()

	// Create a number of test accounts and fund them
	key, _ := crypto.GenerateKey()
	addr := crypto.PubkeyToAddress(key.PublicKey)
	pool.currentState.AddBalance(addr, big.NewInt(1000000))

	txs := types.Transactions{}
	for j := 0; j < int(config.ExecSlotsAll)*2; j++ {
		txs = append(txs, transaction(uint64(j), 100000, key))
	}
	// Import the batch and verify that limits have been enforced
	pool.AddRemotes(txs)
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
}

// Tests that if the transaction count belonging to multiple accounts go above
// some hard threshold, if they are under the minimum guaranteed slot count then
// the transactions are still kept.
func TestTransactionPendingMinimumAllowance(t *testing.T) {
	t.Parallel()

	// Create the pool to test the limit enforcement with
	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}

	config := testTxPoolConfig
	config.ExecSlotsAll = 0

	pool := NewTxPool(config, params.TestChainConfig.Copy(), blockchain, &dummyGovModule{chainConfig: params.TestChainConfig.Copy()})
	defer pool.Stop()

	// Create a number of test accounts and fund them
	keys := make([]*ecdsa.PrivateKey, 5)
	for i := range keys {
		keys[i], _ = crypto.GenerateKey()
		pool.currentState.AddBalance(crypto.PubkeyToAddress(keys[i].PublicKey), big.NewInt(1000000))
	}
	// Generate and queue a batch of transactions
	nonces := make(map[common.Address]uint64)

	txs := types.Transactions{}
	for _, key := range keys {
		addr := crypto.PubkeyToAddress(key.PublicKey)
		for j := 0; j < int(config.ExecSlotsAccount)*2; j++ {
			txs = append(txs, transaction(nonces[addr], 100000, key))
			nonces[addr]++
		}
	}
	// Import the batch and verify that limits have been enforced
	pool.AddRemotes(txs)

	for addr, list := range pool.pending {
		if list.Len() != int(config.ExecSlotsAccount) {
			t.Errorf("addr %x: total pending transactions mismatch: have %d, want %d", addr, list.Len(), config.ExecSlotsAccount)
		}
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
}

// NOTE-Kaia Disable test, because we don't have a pool repricing feature anymore.
// Tests that setting the transaction pool gas price to a higher value correctly
// discards everything cheaper than that and moves any gapped transactions back
// from the pending pool to the queue.
//
// Note, local transactions are never allowed to be dropped.
/*
func TestTransactionPoolRepricing(t *testing.T) {
	t.Parallel()

	// Create the pool to test the pricing enforcement with
	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemDB()))
	blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}

	pool := NewTxPool(testTxPoolConfig, params.TestChainConfig, blockchain)
	defer pool.Stop()

	// Keep track of transaction events to ensure all executables get announced
	events := make(chan NewTxsEvent, 32)
	sub := pool.txFeed.Subscribe(events)
	defer sub.Unsubscribe()

	// Create a number of test accounts and fund them
	keys := make([]*ecdsa.PrivateKey, 4)
	for i := 0; i < len(keys); i++ {
		keys[i], _ = crypto.GenerateKey()
		pool.currentState.AddBalance(crypto.PubkeyToAddress(keys[i].PublicKey), big.NewInt(1000000))
	}
	// Generate and queue a batch of transactions, both pending and queued
	txs := types.Transactions{}

	txs = append(txs, pricedTransaction(0, 100000, big.NewInt(2), keys[0]))
	txs = append(txs, pricedTransaction(1, 100000, big.NewInt(1), keys[0]))
	txs = append(txs, pricedTransaction(2, 100000, big.NewInt(2), keys[0]))

	txs = append(txs, pricedTransaction(0, 100000, big.NewInt(1), keys[1]))
	txs = append(txs, pricedTransaction(1, 100000, big.NewInt(2), keys[1]))
	txs = append(txs, pricedTransaction(2, 100000, big.NewInt(2), keys[1]))

	txs = append(txs, pricedTransaction(1, 100000, big.NewInt(2), keys[2]))
	txs = append(txs, pricedTransaction(2, 100000, big.NewInt(1), keys[2]))
	txs = append(txs, pricedTransaction(3, 100000, big.NewInt(2), keys[2]))

	ltx := pricedTransaction(0, 100000, big.NewInt(1), keys[3])

	// Import the batch and that both pending and queued transactions match up
	pool.AddRemotes(txs)
	pool.AddLocal(ltx)

	pending, queued := pool.Stats()
	if pending != 7 {
		t.Fatalf("pending transactions mismatched: have %d, want %d", pending, 7)
	}
	if queued != 3 {
		t.Fatalf("queued transactions mismatched: have %d, want %d", queued, 3)
	}
	if err := validateEvents(events, 7); err != nil {
		t.Fatalf("original event firing failed: %v", err)
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
	// Reprice the pool and check that underpriced transactions get dropped
	pool.SetGasPrice(big.NewInt(2))

	pending, queued = pool.Stats()
	if pending != 2 {
		t.Fatalf("pending transactions mismatched: have %d, want %d", pending, 2)
	}
	if queued != 5 {
		t.Fatalf("queued transactions mismatched: have %d, want %d", queued, 5)
	}
	if err := validateEvents(events, 0); err != nil {
		t.Fatalf("reprice event firing failed: %v", err)
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
	// NOTE-Kaia Kaia currently accepts remote txs regardless of gas price.
	// TODO-Kaia-RemoveLater Remove or uncomment the code below once the policy for how to
	//         deal with underpriced remote txs is decided.
	// Check that we can't add the old transactions back
	//if err := pool.AddRemote(pricedTransaction(1, 100000, big.NewInt(1), keys[0])); err != ErrUnderpriced {
	//	t.Fatalf("adding underpriced pending transaction error mismatch: have %v, want %v", err, ErrUnderpriced)
	//}
	//if err := pool.AddRemote(pricedTransaction(0, 100000, big.NewInt(1), keys[1])); err != ErrUnderpriced {
	//	t.Fatalf("adding underpriced pending transaction error mismatch: have %v, want %v", err, ErrUnderpriced)
	//}
	//if err := pool.AddRemote(pricedTransaction(2, 100000, big.NewInt(1), keys[2])); err != ErrUnderpriced {
	//	t.Fatalf("adding underpriced queued transaction error mismatch: have %v, want %v", err, ErrUnderpriced)
	//}
	if err := validateEvents(events, 0); err != nil {
		t.Fatalf("post-reprice event firing failed: %v", err)
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
	// However we can add local underpriced transactions
	tx := pricedTransaction(1, 100000, big.NewInt(1), keys[3])
	if err := pool.AddLocal(tx); err != nil {
		t.Fatalf("failed to add underpriced local transaction: %v", err)
	}
	if pending, _ = pool.Stats(); pending != 3 {
		t.Fatalf("pending transactions mismatched: have %d, want %d", pending, 3)
	}
	if err := validateEvents(events, 1); err != nil {
		t.Fatalf("post-reprice local event firing failed: %v", err)
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
	// And we can fill gaps with properly priced transactions
	if err := pool.AddRemote(pricedTransaction(1, 100000, big.NewInt(2), keys[0])); err != nil {
		t.Fatalf("failed to add pending transaction: %v", err)
	}
	if err := pool.AddRemote(pricedTransaction(0, 100000, big.NewInt(2), keys[1])); err != nil {
		t.Fatalf("failed to add pending transaction: %v", err)
	}
	if err := pool.AddRemote(pricedTransaction(2, 100000, big.NewInt(2), keys[2])); err != nil {
		t.Fatalf("failed to add queued transaction: %v", err)
	}
	if err := validateEvents(events, 5); err != nil {
		t.Fatalf("post-reprice event firing failed: %v", err)
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
}
*/

// NOTE-GS Disable test, because we don't have a repricing policy
// TODO-Kaia What's our rule for local transaction ?
// Tests that setting the transaction pool gas price to a higher value does not
// remove local transactions.
/*
func TestTransactionPoolRepricingKeepsLocals(t *testing.T) {
	t.Parallel()

	// Create the pool to test the pricing enforcement with
	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemDB()))
	blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}

	pool := NewTxPool(testTxPoolConfig, params.TestChainConfig, blockchain)
	defer pool.Stop()

	// Create a number of test accounts and fund them
	keys := make([]*ecdsa.PrivateKey, 3)
	for i := 0; i < len(keys); i++ {
		keys[i], _ = crypto.GenerateKey()
		pool.currentState.AddBalance(crypto.PubkeyToAddress(keys[i].PublicKey), big.NewInt(1000*1000000))
	}
	// Create transaction (both pending and queued) with a linearly growing gasprice
	for i := uint64(0); i < 500; i++ {
		// Add pending
		p_tx := pricedTransaction(i, 100000, big.NewInt(int64(i)), keys[2])
		if err := pool.AddLocal(p_tx); err != nil {
			t.Fatal(err)
		}
		// Add queued
		q_tx := pricedTransaction(i+501, 100000, big.NewInt(int64(i)), keys[2])
		if err := pool.AddLocal(q_tx); err != nil {
			t.Fatal(err)
		}
	}
	pending, queued := pool.Stats()
	expPending, expQueued := 500, 500
	validate := func() {
		pending, queued = pool.Stats()
		if pending != expPending {
			t.Fatalf("pending transactions mismatched: have %d, want %d", pending, expPending)
		}
		if queued != expQueued {
			t.Fatalf("queued transactions mismatched: have %d, want %d", queued, expQueued)
		}

		if err := validateTxPoolInternals(pool); err != nil {
			t.Fatalf("pool internal state corrupted: %v", err)
		}
	}
	validate()

	// Reprice the pool and check that nothing is dropped
	pool.SetGasPrice(big.NewInt(2))
	validate()

	pool.SetGasPrice(big.NewInt(2))
	pool.SetGasPrice(big.NewInt(4))
	pool.SetGasPrice(big.NewInt(8))
	pool.SetGasPrice(big.NewInt(100))
	validate()
}
*/

// NOTE-Kaia Disable test, because we accept only transactions with a expected
//         gas price and there is no underpricing policy anymore.
// Tests that when the pool reaches its global transaction limit, underpriced
// transactions are gradually shifted out for more expensive ones and any gapped
// pending transactions are moved into the queue.
//
// Note, local transactions are never allowed to be dropped.
/*
func TestTransactionPoolUnderpricing(t *testing.T) {
	t.Parallel()

	// Create the pool to test the pricing enforcement with
	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemDB()))
	blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}

	config := testTxPoolConfig
	config.ExecSlotsAll = 2
	config.NonExecSlotsAll = 2

	pool := NewTxPool(config, params.TestChainConfig, blockchain)
	defer pool.Stop()

	// Keep track of transaction events to ensure all executables get announced
	events := make(chan NewTxsEvent, 32)
	sub := pool.txFeed.Subscribe(events)
	defer sub.Unsubscribe()

	// Create a number of test accounts and fund them
	keys := make([]*ecdsa.PrivateKey, 4)
	for i := 0; i < len(keys); i++ {
		keys[i], _ = crypto.GenerateKey()
		pool.currentState.AddBalance(crypto.PubkeyToAddress(keys[i].PublicKey), big.NewInt(1000000))
	}
	// Generate and queue a batch of transactions, both pending and queued
	txs := types.Transactions{}

	txs = append(txs, pricedTransaction(0, 100000, big.NewInt(1), keys[0]))
	txs = append(txs, pricedTransaction(1, 100000, big.NewInt(2), keys[0]))

	txs = append(txs, pricedTransaction(1, 100000, big.NewInt(1), keys[1]))

	ltx := pricedTransaction(0, 100000, big.NewInt(1), keys[2])

	// Import the batch and that both pending and queued transactions match up
	pool.AddRemotes(txs)
	pool.AddLocal(ltx)

	pending, queued := pool.Stats()
	if pending != 3 {
		t.Fatalf("pending transactions mismatched: have %d, want %d", pending, 3)
	}
	if queued != 1 {
		t.Fatalf("queued transactions mismatched: have %d, want %d", queued, 1)
	}
	if err := validateEvents(events, 3); err != nil {
		t.Fatalf("original event firing failed: %v", err)
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
	// Ensure that adding an underpriced transaction on block limit fails
	if err := pool.AddRemote(pricedTransaction(0, 100000, big.NewInt(1), keys[1])); err != ErrUnderpriced {
		t.Fatalf("adding underpriced pending transaction error mismatch: have %v, want %v", err, ErrUnderpriced)
	}
	// Ensure that adding high priced transactions drops cheap ones, but not own
	if err := pool.AddRemote(pricedTransaction(0, 100000, big.NewInt(3), keys[1])); err != nil { // +K1:0 => -K1:1 => Pend K0:0, K0:1, K1:0, K2:0; Que -
		t.Fatalf("failed to add well priced transaction: %v", err)
	}
	if err := pool.AddRemote(pricedTransaction(2, 100000, big.NewInt(4), keys[1])); err != nil { // +K1:2 => -K0:0 => Pend K1:0, K2:0; Que K0:1 K1:2
		t.Fatalf("failed to add well priced transaction: %v", err)
	}
	if err := pool.AddRemote(pricedTransaction(3, 100000, big.NewInt(5), keys[1])); err != nil { // +K1:3 => -K0:1 => Pend K1:0, K2:0; Que K1:2 K1:3
		t.Fatalf("failed to add well priced transaction: %v", err)
	}
	pending, queued = pool.Stats()
	if pending != 2 {
		t.Fatalf("pending transactions mismatched: have %d, want %d", pending, 2)
	}
	if queued != 2 {
		t.Fatalf("queued transactions mismatched: have %d, want %d", queued, 2)
	}
	if err := validateEvents(events, 1); err != nil {
		t.Fatalf("additional event firing failed: %v", err)
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
	// Ensure that adding local transactions can push out even higher priced ones
	ltx = pricedTransaction(1, 100000, big.NewInt(0), keys[2])
	if err := pool.AddLocal(ltx); err != nil {
		t.Fatalf("failed to append underpriced local transaction: %v", err)
	}
	ltx = pricedTransaction(0, 100000, big.NewInt(0), keys[3])
	if err := pool.AddLocal(ltx); err != nil {
		t.Fatalf("failed to add new underpriced local transaction: %v", err)
	}
	pending, queued = pool.Stats()
	if pending != 3 {
		t.Fatalf("pending transactions mismatched: have %d, want %d", pending, 3)
	}
	if queued != 1 {
		t.Fatalf("queued transactions mismatched: have %d, want %d", queued, 1)
	}
	if err := validateEvents(events, 2); err != nil {
		t.Fatalf("local event firing failed: %v", err)
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
}
*/

// NOTE-Kaia Disable test, because we accept only transactions with a expected
//         gas price and there is no underpricing policy anymore.
// Tests that more expensive transactions push out cheap ones from the pool, but
// without producing instability by creating gaps that start jumping transactions
// back and forth between queued/pending.
/*
func TestTransactionPoolStableUnderpricing(t *testing.T) {
	t.Parallel()

	// Create the pool to test the pricing enforcement with
	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemDB()))
	blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}

	config := testTxPoolConfig
	config.ExecSlotsAll = 128
	config.NonExecSlotsAll = 0

	pool := NewTxPool(config, params.TestChainConfig, blockchain)
	defer pool.Stop()

	// Keep track of transaction events to ensure all executables get announced
	events := make(chan NewTxsEvent, 32)
	sub := pool.txFeed.Subscribe(events)
	defer sub.Unsubscribe()

	// Create a number of test accounts and fund them
	keys := make([]*ecdsa.PrivateKey, 2)
	for i := 0; i < len(keys); i++ {
		keys[i], _ = crypto.GenerateKey()
		pool.currentState.AddBalance(crypto.PubkeyToAddress(keys[i].PublicKey), big.NewInt(1000000))
	}
	// Fill up the entire queue with the same transaction price points
	txs := types.Transactions{}
	for i := uint64(0); i < config.ExecSlotsAll; i++ {
		txs = append(txs, pricedTransaction(i, 100000, big.NewInt(1), keys[0]))
	}
	pool.AddRemotes(txs)

	pending, queued := pool.Stats()
	if pending != int(config.ExecSlotsAll) {
		t.Fatalf("pending transactions mismatched: have %d, want %d", pending, config.ExecSlotsAll)
	}
	if queued != 0 {
		t.Fatalf("queued transactions mismatched: have %d, want %d", queued, 0)
	}
	if err := validateEvents(events, int(config.ExecSlotsAll)); err != nil {
		t.Fatalf("original event firing failed: %v", err)
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
	// Ensure that adding high priced transactions drops a cheap, but doesn't produce a gap
	if err := pool.AddRemote(pricedTransaction(0, 100000, big.NewInt(3), keys[1])); err != nil {
		t.Fatalf("failed to add well priced transaction: %v", err)
	}
	pending, queued = pool.Stats()
	if pending != int(config.ExecSlotsAll) {
		t.Fatalf("pending transactions mismatched: have %d, want %d", pending, config.ExecSlotsAll)
	}
	if queued != 0 {
		t.Fatalf("queued transactions mismatched: have %d, want %d", queued, 0)
	}
	if err := validateEvents(events, 1); err != nil {
		t.Fatalf("additional event firing failed: %v", err)
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
}
*/

// NOTE-Kaia Disable this test, because we don't have a replacement rule.
// Tests that the pool rejects replacement transactions that don't meet the minimum
// price bump required.
/*
func TestTransactionReplacement(t *testing.T) {
	t.Parallel()

	// Create the pool to test the pricing enforcement with
	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemDB()))
	blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}

	pool := NewTxPool(testTxPoolConfig, params.TestChainConfig, blockchain)
	defer pool.Stop()

	// Keep track of transaction events to ensure all executables get announced
	events := make(chan NewTxsEvent, 32)
	sub := pool.txFeed.Subscribe(events)
	defer sub.Unsubscribe()

	// Create a test account to add transactions with
	key, _ := crypto.GenerateKey()
	pool.currentState.AddBalance(crypto.PubkeyToAddress(key.PublicKey), big.NewInt(1000000000))

	// Add pending transactions, ensuring the minimum price bump is enforced for replacement (for ultra low prices too)
	price := int64(100)
	threshold := (price * (100 + int64(testTxPoolConfig.PriceBump))) / 100

	if err := pool.AddRemote(pricedTransaction(0, 100000, big.NewInt(1), key)); err != nil {
		t.Fatalf("failed to add original cheap pending transaction: %v", err)
	}
	if err := pool.AddRemote(pricedTransaction(0, 100001, big.NewInt(1), key)); err != ErrReplaceUnderpriced {
		t.Fatalf("original cheap pending transaction replacement error mismatch: have %v, want %v", err, ErrReplaceUnderpriced)
	}
	if err := pool.AddRemote(pricedTransaction(0, 100000, big.NewInt(2), key)); err != nil {
		t.Fatalf("failed to replace original cheap pending transaction: %v", err)
	}
	if err := validateEvents(events, 2); err != nil {
		t.Fatalf("cheap replacement event firing failed: %v", err)
	}

	if err := pool.AddRemote(pricedTransaction(0, 100000, big.NewInt(price), key)); err != nil {
		t.Fatalf("failed to add original proper pending transaction: %v", err)
	}
	if err := pool.AddRemote(pricedTransaction(0, 100001, big.NewInt(threshold-1), key)); err != ErrReplaceUnderpriced {
		t.Fatalf("original proper pending transaction replacement error mismatch: have %v, want %v", err, ErrReplaceUnderpriced)
	}
	if err := pool.AddRemote(pricedTransaction(0, 100000, big.NewInt(threshold), key)); err != nil {
		t.Fatalf("failed to replace original proper pending transaction: %v", err)
	}
	if err := validateEvents(events, 2); err != nil {
		t.Fatalf("proper replacement event firing failed: %v", err)
	}
	// Add queued transactions, ensuring the minimum price bump is enforced for replacement (for ultra low prices too)
	if err := pool.AddRemote(pricedTransaction(2, 100000, big.NewInt(1), key)); err != nil {
		t.Fatalf("failed to add original cheap queued transaction: %v", err)
	}
	if err := pool.AddRemote(pricedTransaction(2, 100001, big.NewInt(1), key)); err != ErrReplaceUnderpriced {
		t.Fatalf("original cheap queued transaction replacement error mismatch: have %v, want %v", err, ErrReplaceUnderpriced)
	}
	if err := pool.AddRemote(pricedTransaction(2, 100000, big.NewInt(2), key)); err != nil {
		t.Fatalf("failed to replace original cheap queued transaction: %v", err)
	}

	if err := pool.AddRemote(pricedTransaction(2, 100000, big.NewInt(price), key)); err != nil {
		t.Fatalf("failed to add original proper queued transaction: %v", err)
	}
	if err := pool.AddRemote(pricedTransaction(2, 100001, big.NewInt(threshold-1), key)); err != ErrReplaceUnderpriced {
		t.Fatalf("original proper queued transaction replacement error mismatch: have %v, want %v", err, ErrReplaceUnderpriced)
	}
	if err := pool.AddRemote(pricedTransaction(2, 100000, big.NewInt(threshold), key)); err != nil {
		t.Fatalf("failed to replace original proper queued transaction: %v", err)
	}

	if err := validateEvents(events, 0); err != nil {
		t.Fatalf("queued replacement event firing failed: %v", err)
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
}
*/

// TestBlobTransactions tests a few scenarios regarding the EIP-4844
// BlobTransaction.
func TestBlobTransactions(t *testing.T) {
	t.Parallel()

	// Create the pool to test the status retrievals with
	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}

	testChainConfig := params.TestKaiaConfig("osaka")
	// Assume that a valid value is entered for gasPrice(baseFee).
	testChainConfig.Governance.KIP71.LowerBoundBaseFee = 1
	testChainConfig.Governance.KIP71.UpperBoundBaseFee = 1

	pool := NewTxPool(testTxPoolConfig, testChainConfig, blockchain, &dummyGovModule{chainConfig: testChainConfig})
	defer pool.Stop()

	// Create the test accounts
	var (
		key, _ = crypto.GenerateKey()
		addr   = crypto.PubkeyToAddress(key.PublicKey)
	)
	testAddBalance(pool, addr, big.NewInt(params.KAIA))

	for _, tt := range []struct {
		name          string
		tx            *types.Transaction
		expectedError error
	}{
		{
			// Test that valid blob transactions pass all validations
			name:          "accept-valid-blob-transaction",
			tx:            blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), pool.blobBaseFee, key, 1, nil),
			expectedError: nil,
		},
		{
			// Test that blob transaction with maximum allowed blobs passes validation
			name:          "accept-blob-transaction-with-max-blobs",
			tx:            blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), pool.blobBaseFee, key, params.BlobTxMaxBlobs, nil),
			expectedError: nil,
		},
		{
			// Test rejection of blob transaction without sidecar
			name:          "reject-blob-transaction-without-sidecar",
			tx:            blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), pool.blobBaseFee, key, 1, nil).WithoutBlobTxSidecar(),
			expectedError: errors.New("missing sidecar in blob transaction"),
		},
		{
			// Test rejection of blob transaction with blob fee cap too low
			name:          "reject-blob-transaction-with-low-blob-fee-cap",
			tx:            blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), new(big.Int).Sub(pool.blobBaseFee, common.Big1), key, 1, nil),
			expectedError: fmt.Errorf("%w: blob fee cap %v, minimum needed %v", ErrTxGasPriceTooLow, new(big.Int).Sub(pool.blobBaseFee, common.Big1), pool.blobBaseFee),
		},
		{
			// Test rejection of blob transaction without blob
			name:          "reject-blob-transaction-without-blob",
			tx:            blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), pool.blobBaseFee, key, 0, nil),
			expectedError: errors.New("blobless blob transaction"),
		},
		{
			// Test rejection of blob transaction with too many blobs
			name:          "reject-blob-transaction-with-too-many-blobs",
			tx:            blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), pool.blobBaseFee, key, params.BlobTxMaxBlobs+1, nil),
			expectedError: fmt.Errorf("too many blobs in transaction: have %d, permitted %d", params.BlobTxMaxBlobs+1, params.BlobTxMaxBlobs),
		},
		{
			// Test rejection of blob transaction with mismatched blob count
			name: "reject-blob-transaction-with-mismatched-blob-count",
			tx: blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), pool.blobBaseFee, key, params.BlobTxMaxBlobs, func(sc *types.BlobTxSidecar) {
				// Add an extra blob to sidecar but keep hashes the same
				extraBlob := kzg4844.Blob{}
				sc.Blobs = append(sc.Blobs, extraBlob)
			}),
			expectedError: fmt.Errorf("invalid number of %d blobs compared to %d blob hashes", params.BlobTxMaxBlobs+1, params.BlobTxMaxBlobs),
		},
		{
			// Test rejection of blob transaction with invalid commitment number
			name: "reject-blob-transaction-with-mismatched-commitment-number",
			tx: blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), pool.blobBaseFee, key, params.BlobTxMaxBlobs, func(sc *types.BlobTxSidecar) {
				// Add an extra commitment to sidecar but keep hashes the same
				extraCommitment := kzg4844.Commitment{}
				sc.Commitments = append(sc.Commitments, extraCommitment)
			}),
			expectedError: fmt.Errorf("invalid number of %d blob commitments compared to %d blob hashes", params.BlobTxMaxBlobs+1, params.BlobTxMaxBlobs),
		},
		{
			// Test rejection of blob transaction with invalid commitment hash
			name: "reject-blob-transaction-with-invalid-commitment-hash",
			tx: blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), pool.blobBaseFee, key, params.BlobTxMaxBlobs, func(sc *types.BlobTxSidecar) {
				// Modify the commitment to make hash mismatch
				sc.Commitments[0][0] ^= 0xFF
			}),
			expectedError: errors.New("mismatches transaction"),
		},
		{
			// Test rejection of blob transaction with invalid proof count
			name: "reject-blob-transaction-with-invalid-proof-count",
			tx: blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), pool.blobBaseFee, key, params.BlobTxMaxBlobs, func(sc *types.BlobTxSidecar) {
				// Remove one proof to make count invalid
				if len(sc.Proofs) > 0 {
					sc.Proofs = sc.Proofs[:len(sc.Proofs)-1]
				}
			}),
			expectedError: fmt.Errorf("invalid number of %d blob proofs expected %d", params.BlobTxMaxBlobs*kzg4844.CellProofsPerBlob-1, params.BlobTxMaxBlobs*kzg4844.CellProofsPerBlob),
		},
		{
			// Test rejection of blob transaction with invalid cell proofs
			name: "reject-blob-transaction-with-invalid-cell-proofs",
			tx: blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), pool.blobBaseFee, key, 1, func(sc *types.BlobTxSidecar) {
				// Corrupt the first proof
				if len(sc.Proofs) > 0 {
					sc.Proofs[0][0] ^= 0xFF
				}
			}),
			expectedError: errors.New("invalid point encoding"),
		},
		{
			// Test rejection of blob transaction with invalid sidecar version
			name: "reject-blob-transaction-with-invalid-sidecar-version",
			tx: blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), pool.blobBaseFee, key, 1, func(sc *types.BlobTxSidecar) {
				sc.Version = types.BlobSidecarVersion0
			}),
			expectedError: fmt.Errorf("blob sidecar version %d not supported", types.BlobSidecarVersion0),
		},
	} {
		err := pool.addTx(tt.tx, false)
		if tt.expectedError == nil {
			if err != nil {
				t.Fatalf("%s: expected no error, got %v", tt.name, err)
			}
		} else {
			if err == nil {
				t.Fatalf("%s: expected error %v, got nil", tt.name, tt.expectedError)
			}
			// For errors that need string matching, check if the error message contains expected text
			if !errors.Is(err, tt.expectedError) && !strings.Contains(err.Error(), tt.expectedError.Error()) {
				t.Fatalf("%s: error mismatch: expected %v, got %v", tt.name, tt.expectedError, err)
			}
		}
		if err := validateTxPoolInternals(pool); err != nil {
			t.Fatalf("%s: pool internal state corrupted: %v", tt.name, err)
		}
		pool.Clear()
	}
}

// TestSetCodeTransactions tests a few scenarios regarding the EIP-7702
// SetCodeTx.
func TestSetCodeTransactions(t *testing.T) {
	t.Parallel()

	// Create the pool to test the status retrievals with
	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}

	testChainConfig := params.TestKaiaConfig("prague")

	pool := NewTxPool(testTxPoolConfig, testChainConfig, blockchain, &dummyGovModule{chainConfig: testChainConfig})
	defer pool.Stop()

	// Create the test accounts
	var (
		keyA, _ = crypto.GenerateKey()
		keyB, _ = crypto.GenerateKey()
		keyC, _ = crypto.GenerateKey()
		addrA   = crypto.PubkeyToAddress(keyA.PublicKey)
		addrB   = crypto.PubkeyToAddress(keyB.PublicKey)
		addrC   = crypto.PubkeyToAddress(keyC.PublicKey)
	)
	testAddBalance(pool, addrA, big.NewInt(params.KAIA))
	testAddBalance(pool, addrB, big.NewInt(params.KAIA))
	testAddBalance(pool, addrC, big.NewInt(params.KAIA))

	for _, tt := range []struct {
		name    string
		pending int
		queued  int
		run     func(string)
	}{
		{
			// Check that only one in-flight transaction is allowed for accounts
			// with delegation set.
			name:    "accept-one-inflight-tx-of-delegated-account",
			pending: 1,
			run: func(name string) {
				aa := common.Address{0xaa, 0xaa}
				statedb.SetCode(addrA, append(types.DelegationPrefix, aa.Bytes()...))
				statedb.SetCode(aa, []byte{byte(vm.ADDRESS), byte(vm.PUSH0), byte(vm.SSTORE)})

				// Send gapped transaction, it should be rejected.
				if err := pool.addTx(pricedTransaction(2, 100000, big.NewInt(1), keyA), false); !errors.Is(err, ErrOutOfOrderTxFromDelegated) {
					t.Fatalf("%s: error mismatch: want %v, have %v", name, ErrOutOfOrderTxFromDelegated, err)
				}

				// Send transactions. First is accepted, second is rejected.
				if err := pool.addTx(pricedTransaction(0, 100000, big.NewInt(1), keyA), false); err != nil {
					t.Fatalf("%s: failed to add remote transaction: %v", name, err)
				}
				// Second and further transactions shall be rejected
				if err := pool.addTx(pricedTransaction(1, 100000, big.NewInt(1), keyA), false); !errors.Is(err, ErrInflightTxLimitReached) {
					t.Fatalf("%s: error mismatch: want %v, have %v", name, ErrInflightTxLimitReached, err)
				}
				// Check gapped transaction again.
				if err := pool.addTx(pricedTransaction(2, 100000, big.NewInt(1), keyA), false); !errors.Is(err, ErrInflightTxLimitReached) {
					t.Fatalf("%s: error mismatch: want %v, have %v", name, ErrInflightTxLimitReached, err)
				}
				// Replace by fee.
				if err := pool.addTx(pricedTransaction(0, 100000, big.NewInt(10), keyA), false); err != nil {
					t.Fatalf("%s: failed to replace with remote transaction: %v", name, err)
				}
				// Reset the delegation, avoid leaking state into the other tests
				statedb.SetCode(addrA, nil)
			},
		},
		{
			// This test is analogous to the previous one, but the delegation is pending
			// instead of set.
			name:    "allow-one-tx-from-pooled-delegation",
			pending: 2,
			run: func(name string) {
				// Create a pending delegation request from B.
				if err := pool.addTx(setCodeTx(0, keyA, []unsignedAuth{{0, keyB}}), false); err != nil {
					t.Fatalf("%s: failed to add with remote setcode transaction: %v", name, err)
				}
				// First transaction from B is accepted.
				if err := pool.addTx(pricedTransaction(0, 100000, big.NewInt(1), keyB), false); err != nil {
					t.Fatalf("%s: failed to add remote transaction: %v", name, err)
				}
				// Second transaction fails due to limit.
				if err := pool.addTx(pricedTransaction(1, 100000, big.NewInt(1), keyB), false); !errors.Is(err, ErrInflightTxLimitReached) {
					t.Fatalf("%s: error mismatch: want %v, have %v", name, ErrInflightTxLimitReached, err)
				}
				// Replace by fee for first transaction from B works.
				if err := pool.addTx(pricedTransaction(0, 100000, big.NewInt(2), keyB), false); err != nil {
					t.Fatalf("%s: failed to add remote transaction: %v", name, err)
				}
			},
		},
		{
			// This is the symmetric case of the previous one, where the delegation request
			// is received after the transaction. The resulting state shall be the same.
			name:    "accept-authorization-from-sender-of-one-inflight-tx",
			pending: 2,
			run: func(name string) {
				// The first in-flight transaction is accepted.
				if err := pool.addTx(pricedTransaction(0, 100000, big.NewInt(1), keyB), false); err != nil {
					t.Fatalf("%s: failed to add with pending delegation: %v", name, err)
				}
				// Delegation is accepted.
				if err := pool.addTx(setCodeTx(0, keyA, []unsignedAuth{{0, keyB}}), false); err != nil {
					t.Fatalf("%s: failed to add remote transaction: %v", name, err)
				}
				// The second in-flight transaction is rejected.
				if err := pool.addTx(pricedTransaction(1, 100000, big.NewInt(1), keyB), false); !errors.Is(err, ErrInflightTxLimitReached) {
					t.Fatalf("%s: error mismatch: want %v, have %v", name, ErrInflightTxLimitReached, err)
				}
			},
		},
		{
			name:    "reject-authorization-from-sender-with-more-than-one-inflight-tx",
			pending: 2,
			run: func(name string) {
				// Submit two transactions.
				if err := pool.addTx(pricedTransaction(0, 100000, big.NewInt(1), keyB), false); err != nil {
					t.Fatalf("%s: failed to add with pending delegation: %v", name, err)
				}
				if err := pool.addTx(pricedTransaction(1, 100000, big.NewInt(1), keyB), false); err != nil {
					t.Fatalf("%s: failed to add with pending delegation: %v", name, err)
				}
				// Delegation rejected since two txs are already in-flight.
				if err := pool.addTx(setCodeTx(0, keyA, []unsignedAuth{{0, keyB}}), false); !errors.Is(err, ErrAuthorityReserved) {
					t.Fatalf("%s: error mismatch: want %v, have %v", name, ErrAuthorityReserved, err)
				}
			},
		},
		{
			name:    "allow-setcode-tx-with-pending-authority-tx",
			pending: 2,
			run: func(name string) {
				// Send two transactions where the first has no conflicting delegations and
				// the second should be allowed despite conflicting with the authorities in the first.
				if err := pool.addTx(setCodeTx(0, keyA, []unsignedAuth{{1, keyC}}), false); err != nil {
					t.Fatalf("%s: failed to add with remote setcode transaction: %v", name, err)
				}
				if err := pool.addTx(setCodeTx(0, keyB, []unsignedAuth{{1, keyC}}), false); err != nil {
					t.Fatalf("%s: failed to add conflicting delegation: %v", name, err)
				}
			},
		},
		{
			name:    "replace-by-fee-setcode-tx",
			pending: 1,
			run: func(name string) {
				if err := pool.addTx(setCodeTx(0, keyB, []unsignedAuth{{1, keyC}}), false); err != nil {
					t.Fatalf("%s: failed to add with remote setcode transaction: %v", name, err)
				}
				if err := pool.addTx(pricedSetCodeTx(0, 250000, big.NewInt(2000), big.NewInt(2), keyB, []unsignedAuth{{0, keyC}}), false); err != nil {
					t.Fatalf("%s: failed to add with remote setcode transaction: %v", name, err)
				}
			},
		},
		{
			name:    "allow-more-than-one-tx-from-replaced-authority",
			pending: 3,
			run: func(name string) {
				// Send transaction from A with B as an authority.
				if err := pool.addTx(pricedSetCodeTx(0, 250000, big.NewInt(10), big.NewInt(3), keyA, []unsignedAuth{{0, keyB}}), false); err != nil {
					t.Fatalf("%s: failed to add with remote setcode transaction: %v", name, err)
				}
				// Replace transaction with another having C as an authority.
				if err := pool.addTx(pricedSetCodeTx(0, 250000, big.NewInt(3000), big.NewInt(300), keyA, []unsignedAuth{{0, keyC}}), false); err != nil {
					t.Fatalf("%s: failed to add with remote setcode transaction: %v", name, err)
				}
				// B should not be considred as having an in-flight delegation, so
				// should allow more than one pooled transaction.
				if err := pool.addTx(pricedTransaction(0, 100000, big.NewInt(10), keyB), false); err != nil {
					t.Fatalf("%s: failed to replace with remote transaction: %v", name, err)
				}
				if err := pool.addTx(pricedTransaction(1, 100000, big.NewInt(10), keyB), false); err != nil {
					t.Fatalf("%s: failed to replace with remote transaction: %v", name, err)
				}
			},
		},
		{
			// This test is analogous to the previous one, but the replaced
			// transaction is self-sponsored.
			name:    "allow-tx-from-replaced-self-sponsor-authority",
			pending: 3,
			run: func(name string) {
				// Send transaction from A with A as an authority.
				if err := pool.addTx(pricedSetCodeTx(0, 250000, big.NewInt(10), big.NewInt(3), keyA, []unsignedAuth{{0, keyA}}), false); err != nil {
					t.Fatalf("%s: failed to add with remote setcode transaction: %v", name, err)
				}
				// Replace transaction with a transaction with B as an authority.
				if err := pool.addTx(pricedSetCodeTx(0, 250000, big.NewInt(30), big.NewInt(30), keyA, []unsignedAuth{{0, keyB}}), false); err != nil {
					t.Fatalf("%s: failed to add with remote setcode transaction: %v", name, err)
				}
				// The one in-flight transaction limit from A no longer applies, so we
				// can stack a second transaction for the account.
				if err := pool.addTx(pricedTransaction(1, 100000, big.NewInt(1000), keyA), false); err != nil {
					t.Fatalf("%s: failed to replace with remote transaction: %v", name, err)
				}
				// B should still be able to send transactions.
				if err := pool.addTx(pricedTransaction(0, 100000, big.NewInt(1000), keyB), false); err != nil {
					t.Fatalf("%s: failed to replace with remote transaction: %v", name, err)
				}
				// However B still has the limitation to one in-flight transaction.
				if err := pool.addTx(pricedTransaction(1, 100000, big.NewInt(1), keyB), false); !errors.Is(err, ErrInflightTxLimitReached) {
					t.Fatalf("%s: error mismatch: want %v, have %v", name, ErrInflightTxLimitReached, err)
				}
			},
		},
		{
			name:    "replacements-respect-inflight-tx-count",
			pending: 2,
			run: func(name string) {
				// Send transaction from A with B as an authority.
				if err := pool.addTx(pricedSetCodeTx(0, 250000, big.NewInt(10), big.NewInt(3), keyA, []unsignedAuth{{0, keyB}}), false); err != nil {
					t.Fatalf("%s: failed to add with remote setcode transaction: %v", name, err)
				}
				// Send two transactions from B. Only the first should be accepted due
				// to in-flight limit.
				if err := pool.addTx(pricedTransaction(0, 100000, big.NewInt(1), keyB), false); err != nil {
					t.Fatalf("%s: failed to add remote transaction: %v", name, err)
				}
				if err := pool.addTx(pricedTransaction(1, 100000, big.NewInt(1), keyB), false); !errors.Is(err, ErrInflightTxLimitReached) {
					t.Fatalf("%s: error mismatch: want %v, have %v", name, ErrInflightTxLimitReached, err)
				}
				// Replace the in-flight transaction from B.
				if err := pool.addTx(pricedTransaction(0, 100000, big.NewInt(30), keyB), false); err != nil {
					t.Fatalf("%s: failed to replace with remote transaction: %v", name, err)
				}
				// Ensure the in-flight limit for B is still in place.
				if err := pool.addTx(pricedTransaction(1, 100000, big.NewInt(1), keyB), false); !errors.Is(err, ErrInflightTxLimitReached) {
					t.Fatalf("%s: error mismatch: want %v, have %v", name, ErrInflightTxLimitReached, err)
				}
			},
		},
		{
			// Since multiple authorizations can be pending simultaneously, replacing
			// one of them should not break the one in-flight-transaction limit.
			name:    "track-multiple-conflicting-delegations",
			pending: 3,
			run: func(name string) {
				// Send two setcode txs both with C as an authority.
				if err := pool.addTx(pricedSetCodeTx(0, 250000, big.NewInt(10), big.NewInt(3), keyA, []unsignedAuth{{0, keyC}}), false); err != nil {
					t.Fatalf("%s: failed to add with remote setcode transaction: %v", name, err)
				}
				if err := pool.addTx(pricedSetCodeTx(0, 250000, big.NewInt(30), big.NewInt(30), keyB, []unsignedAuth{{0, keyC}}), false); err != nil {
					t.Fatalf("%s: failed to add with remote setcode transaction: %v", name, err)
				}
				// Replace the tx from A with a non-setcode tx.
				if err := pool.addTx(pricedTransaction(0, 100000, big.NewInt(1000), keyA), false); err != nil {
					t.Fatalf("%s: failed to replace with remote transaction: %v", name, err)
				}
				// Make sure we can only pool one tx from keyC since it is still a
				// pending authority.
				if err := pool.addTx(pricedTransaction(0, 100000, big.NewInt(1000), keyC), false); err != nil {
					t.Fatalf("%s: failed to added single pooled for account with pending delegation: %v", name, err)
				}
				if err, want := pool.addTx(pricedTransaction(1, 100000, big.NewInt(1000), keyC), false), ErrInflightTxLimitReached; !errors.Is(err, want) {
					t.Fatalf("%s: error mismatch: want %v, have %v", name, want, err)
				}
			},
		},
		{
			name:    "remove-hash-from-authority-tracker",
			pending: 10,
			run: func(name string) {
				var keys []*ecdsa.PrivateKey
				for range 30 {
					key, _ := crypto.GenerateKey()
					keys = append(keys, key)
					addr := crypto.PubkeyToAddress(key.PublicKey)
					testAddBalance(pool, addr, big.NewInt(params.KAIA))
				}
				// Create a transactions with 3 unique auths so the lookup's auth map is
				// filled with addresses.
				for i := 0; i < 30; i += 3 {
					if err := pool.addTx(pricedSetCodeTx(0, 250000, big.NewInt(10), big.NewInt(3), keys[i], []unsignedAuth{{0, keys[i]}, {0, keys[i+1]}, {0, keys[i+2]}}), false); err != nil {
						t.Fatalf("%s: failed to add with remote setcode transaction: %v", name, err)
					}
				}
				// Replace one of the transactions with a normal transaction so that the
				// original hash is removed from the tracker. The hash should be
				// associated with 3 different authorities.
				if err := pool.addTx(pricedTransaction(0, 100000, big.NewInt(1000), keys[0]), false); err != nil {
					t.Fatalf("%s: failed to replace with remote transaction: %v", name, err)
				}
			},
		},
	} {
		tt.run(tt.name)
		pending, queued := pool.Stats()
		if pending != tt.pending {
			t.Fatalf("%s: pending transactions mismatched: have %d, want %d", tt.name, pending, tt.pending)
		}
		if queued != tt.queued {
			t.Fatalf("%s: queued transactions mismatched: have %d, want %d", tt.name, queued, tt.queued)
		}
		if err := validateTxPoolInternals(pool); err != nil {
			t.Fatalf("%s: pool internal state corrupted: %v", tt.name, err)
		}
		pool.Clear()
	}
}

// Tests that local transactions are journaled to disk, but remote transactions
// get discarded between restarts.
func TestTransactionJournaling(t *testing.T)         { testTransactionJournaling(t, false) }
func TestTransactionJournalingNoLocals(t *testing.T) { testTransactionJournaling(t, true) }

func testTransactionJournaling(t *testing.T, nolocals bool) {
	t.Parallel()

	// Create a temporary file for the journal
	journal := t.TempDir()

	// Clean up the temporary file, we only need the path for now
	os.Remove(journal)

	// Create the original pool to inject transaction into the journal
	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}

	config := testTxPoolConfig
	config.NoLocals = nolocals
	config.Journal = journal
	config.JournalInterval = time.Second

	pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})

	// Create two test accounts to ensure remotes expire but locals do not
	local, _ := crypto.GenerateKey()
	remote, _ := crypto.GenerateKey()

	testAddBalance(pool, crypto.PubkeyToAddress(local.PublicKey), big.NewInt(1000000000))
	testAddBalance(pool, crypto.PubkeyToAddress(remote.PublicKey), big.NewInt(1000000000))

	// Add three local and a remote transactions and ensure they are queued up
	if err := pool.AddLocal(pricedTransaction(0, 100000, big.NewInt(1), local)); err != nil {
		t.Fatalf("failed to add local transaction: %v", err)
	}
	if err := pool.AddLocal(pricedTransaction(1, 100000, big.NewInt(1), local)); err != nil {
		t.Fatalf("failed to add local transaction: %v", err)
	}
	if err := pool.AddLocal(pricedTransaction(2, 100000, big.NewInt(1), local)); err != nil {
		t.Fatalf("failed to add local transaction: %v", err)
	}
	if err := pool.AddRemote(pricedTransaction(0, 100000, big.NewInt(1), remote)); err != nil {
		t.Fatalf("failed to add remote transaction: %v", err)
	}
	pending, queued := pool.Stats()
	if pending != 4 {
		t.Fatalf("pending transactions mismatched: have %d, want %d", pending, 4)
	}
	if queued != 0 {
		t.Fatalf("queued transactions mismatched: have %d, want %d", queued, 0)
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
	// Terminate the old pool, bump the local nonce, create a new pool and ensure relevant transaction survive
	pool.Stop()
	statedb.SetNonce(crypto.PubkeyToAddress(local.PublicKey), 1)
	blockchain = &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}

	pool = NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})

	pending, queued = pool.Stats()
	if queued != 0 {
		t.Fatalf("queued transactions mismatched: have %d, want %d", queued, 0)
	}
	if nolocals {
		if pending != 0 {
			t.Fatalf("pending transactions mismatched: have %d, want %d", pending, 0)
		}
	} else {
		if pending != 2 {
			t.Fatalf("pending transactions mismatched: have %d, want %d", pending, 2)
		}
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
	// Bump the nonce temporarily and ensure the newly invalidated transaction is removed
	statedb.SetNonce(crypto.PubkeyToAddress(local.PublicKey), 2)
	pool.lockedReset(nil, nil)
	time.Sleep(2 * config.JournalInterval)
	pool.Stop()

	statedb.SetNonce(crypto.PubkeyToAddress(local.PublicKey), 1)
	blockchain = &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
	pool = NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})

	pending, queued = pool.Stats()
	if pending != 0 {
		t.Fatalf("pending transactions mismatched: have %d, want %d", pending, 0)
	}
	if nolocals {
		if queued != 0 {
			t.Fatalf("queued transactions mismatched: have %d, want %d", queued, 0)
		}
	} else {
		if queued != 1 {
			t.Fatalf("queued transactions mismatched: have %d, want %d", queued, 1)
		}
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
	pool.Stop()
}

// TestTransactionStatusCheck tests that the pool can correctly retrieve the
// pending status of individual transactions.
func TestTransactionStatusCheck(t *testing.T) {
	t.Parallel()

	// Create the pool to test the status retrievals with
	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}

	pool := NewTxPool(testTxPoolConfig, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})
	defer pool.Stop()

	// Create the test accounts to check various transaction statuses with
	keys := make([]*ecdsa.PrivateKey, 3)
	for i := range keys {
		keys[i], _ = crypto.GenerateKey()
		testAddBalance(pool, crypto.PubkeyToAddress(keys[i].PublicKey), big.NewInt(1000000))
	}
	// Generate and queue a batch of transactions, both pending and queued
	txs := types.Transactions{}

	txs = append(txs, pricedTransaction(0, 100000, big.NewInt(1), keys[0])) // Pending only
	txs = append(txs, pricedTransaction(0, 100000, big.NewInt(1), keys[1])) // Pending and queued
	txs = append(txs, pricedTransaction(2, 100000, big.NewInt(1), keys[1]))
	txs = append(txs, pricedTransaction(2, 100000, big.NewInt(1), keys[2])) // Queued only

	// Import the transaction and ensure they are correctly added
	pool.AddRemotes(txs)

	pending, queued := pool.Stats()
	if pending != 2 {
		t.Fatalf("pending transactions mismatched: have %d, want %d", pending, 2)
	}
	if queued != 2 {
		t.Fatalf("queued transactions mismatched: have %d, want %d", queued, 2)
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
	// Retrieve the status of each transaction and validate them
	hashes := make([]common.Hash, len(txs))
	for i, tx := range txs {
		hashes[i] = tx.Hash()
	}
	hashes = append(hashes, common.Hash{})

	statuses := pool.Status(hashes)
	expect := []TxStatus{TxStatusPending, TxStatusPending, TxStatusQueued, TxStatusQueued, TxStatusUnknown}

	for i := range statuses {
		if statuses[i] != expect[i] {
			t.Errorf("transaction %d: status mismatch: have %v, want %v", i, statuses[i], expect[i])
		}
	}
}

func TestDynamicFeeTransactionVeryHighValues(t *testing.T) {
	t.Parallel()

	pool, key := setupTxPool()
	defer pool.Stop()

	veryBigNumber := big.NewInt(1)
	veryBigNumber.Lsh(veryBigNumber, 300)

	tx := dynamicFeeTx(0, 100, big.NewInt(1), veryBigNumber, key)
	if err := pool.AddRemote(tx); err != ErrTipVeryHigh {
		t.Error("expected", ErrTipVeryHigh, "got", err)
	}

	tx2 := dynamicFeeTx(0, 100, veryBigNumber, big.NewInt(1), key)
	if err := pool.AddRemote(tx2); err != ErrFeeCapVeryHigh {
		t.Error("expected", ErrFeeCapVeryHigh, "got", err)
	}
}

func TestDynamicFeeTransactionHasNotSameGasPrice(t *testing.T) {
	t.Parallel()

	pool, key := setupTxPoolWithConfig(params.TestKaiaConfig("ethTxType"))
	defer pool.Stop()

	// Ensure gasFeeCap is greater than or equal to gasTipCap.
	tx := dynamicFeeTx(0, 100, big.NewInt(1), big.NewInt(2), key)
	if err := pool.AddRemote(tx); err != ErrTipAboveFeeCap {
		t.Error("expected", ErrTipAboveFeeCap, "got", err)
	}

	// The GasTipCap is equal to gasPrice that config at TxPool.
	tx2 := dynamicFeeTx(0, 100, big.NewInt(2), big.NewInt(2), key)
	if err := pool.AddRemote(tx2); err != ErrInvalidGasTipCap {
		t.Error("expected", ErrInvalidGasTipCap, "got", err)
	}
}

func TestDynamicFeeTransactionAccepted(t *testing.T) {
	t.Parallel()

	pool, key := setupTxPool()
	defer pool.Stop()

	testAddBalance(pool, crypto.PubkeyToAddress(key.PublicKey), big.NewInt(1000000))

	tx := dynamicFeeTx(0, 21000, big.NewInt(1), big.NewInt(1), key)
	if err := pool.AddRemote(tx); err != nil {
		t.Error("error", "got", err)
	}

	tx2 := dynamicFeeTx(1, 21000, big.NewInt(1), big.NewInt(1), key)
	if err := pool.AddRemote(tx2); err != nil {
		t.Error("error", "got", err)
	}
}

// TestDynamicFeeTransactionNotAcceptedNotEnableHardfork tests that the pool didn't accept dynamic tx if the pool didn't enable eip1559 hardfork.
func TestDynamicFeeTransactionNotAcceptedNotEnableHardfork(t *testing.T) {
	t.Parallel()

	pool, key := setupTxPoolWithConfig(params.TestKaiaConfig("london"))
	defer pool.Stop()

	tx := dynamicFeeTx(0, 21000, big.NewInt(1), big.NewInt(1), key)
	if err := pool.AddRemote(tx); err != ErrTxTypeNotSupported {
		t.Error("expected", ErrTxTypeNotSupported, "got", err)
	}

	if err := pool.AddLocal(tx); err != ErrTxTypeNotSupported {
		t.Error("expected", ErrTxTypeNotSupported, "got", err)
	}
}

func TestDynamicFeeTransactionAcceptedEip1559(t *testing.T) {
	t.Parallel()
	baseFee := big.NewInt(30)

	pool, key := setupTxPool()
	defer pool.Stop()
	pool.SetGasPrice(baseFee)

	testAddBalance(pool, crypto.PubkeyToAddress(key.PublicKey), big.NewInt(10000000000))

	tx := dynamicFeeTx(0, 21000, big.NewInt(30), big.NewInt(30), key)
	if err := pool.AddRemote(tx); err != nil {
		t.Error("error", "got", err)
	}

	tx1 := dynamicFeeTx(1, 21000, big.NewInt(30), big.NewInt(1), key)
	if err := pool.AddRemote(tx1); err != nil {
		assert.Equal(t, ErrInvalidGasTipCap, err)
	}

	tx2 := dynamicFeeTx(2, 21000, big.NewInt(40), big.NewInt(30), key)
	if err := pool.AddRemote(tx2); err != nil {
		assert.Equal(t, ErrInvalidGasFeeCap, err)
	}
}

// TestDynamicFeeTransactionAccepted tests that pool accept the transaction which has gasFeeCap bigger than or equal to baseFee.
func TestDynamicFeeTransactionAcceptedMagma(t *testing.T) {
	t.Parallel()
	baseFee := big.NewInt(30)

	pool, key := setupTxPool()
	defer pool.Stop()
	pool.SetBaseFee(baseFee)

	testAddBalance(pool, crypto.PubkeyToAddress(key.PublicKey), big.NewInt(10000000000))

	// The GasFeeCap equal to baseFee and gasTipCap is lower than baseFee(ignored).
	tx := dynamicFeeTx(0, 21000, big.NewInt(30), big.NewInt(1), key)
	if err := pool.AddRemote(tx); err != nil {
		t.Error("error", "got", err)
	}

	// The GasFeeCap bigger than baseFee and gasTipCap is equal to baseFee(ignored).
	tx2 := dynamicFeeTx(1, 21000, big.NewInt(40), big.NewInt(30), key)
	if err := pool.AddRemote(tx2); err != nil {
		t.Error("error", "got", err)
	}

	// The GasFeeCap greater than baseFee and gasTipCap is bigger than baseFee(ignored).
	tx3 := dynamicFeeTx(2, 21000, big.NewInt(50), big.NewInt(50), key)
	if err := pool.AddRemote(tx3); err != nil {
		t.Error("error", "got", err)
	}
}

func TestTransactionAcceptedEip1559(t *testing.T) {
	t.Parallel()
	baseFee := big.NewInt(30)

	pool, key := setupTxPool()
	defer pool.Stop()
	pool.SetBaseFee(baseFee)

	testAddBalance(pool, crypto.PubkeyToAddress(key.PublicKey), big.NewInt(10000000000))

	// The transaction's gasPrice equal to baseFee.
	tx1 := pricedTransaction(0, 21000, big.NewInt(30), key)
	if err := pool.AddRemote(tx1); err != nil {
		t.Error("error", "got", err)
	}

	// The transaction's gasPrice bigger than baseFee.
	tx2 := pricedTransaction(1, 21000, big.NewInt(40), key)
	if err := pool.AddRemote(tx2); err != nil {
		assert.Equal(t, ErrInvalidUnitPrice, err)
	}
}

// TestTransactionAccepted tests that pool accepted transaction which has gasPrice bigger than or equal to baseFee.
func TestTransactionAcceptedMagma(t *testing.T) {
	t.Parallel()
	baseFee := big.NewInt(30)

	pool, key := setupTxPool()
	defer pool.Stop()
	pool.SetBaseFee(baseFee)

	testAddBalance(pool, crypto.PubkeyToAddress(key.PublicKey), big.NewInt(10000000000))

	// The transaction's gasPrice equal to baseFee.
	tx1 := pricedTransaction(0, 21000, big.NewInt(30), key)
	if err := pool.AddRemote(tx1); err != nil {
		t.Error("error", "got", err)
	}

	// The transaction's gasPrice bigger than baseFee.
	tx2 := pricedTransaction(1, 21000, big.NewInt(40), key)
	if err := pool.AddRemote(tx2); err != nil {
		t.Error("error", "got", err)
	}
}

func TestCancelTransactionAcceptedMagma(t *testing.T) {
	t.Parallel()
	baseFee := big.NewInt(30)

	pool, key := setupTxPool()
	defer pool.Stop()
	pool.SetBaseFee(baseFee)

	sender := crypto.PubkeyToAddress(key.PublicKey)
	testAddBalance(pool, sender, big.NewInt(10000000000))

	// The transaction's gasPrice equal to baseFee.
	tx1 := pricedTransaction(0, 21000, big.NewInt(30), key)
	if err := pool.AddRemote(tx1); err != nil {
		t.Error("error", "got", err)
	}
	tx2 := pricedTransaction(1, 21000, big.NewInt(30), key)
	if err := pool.AddRemote(tx2); err != nil {
		t.Error("error", "got", err)
	}
	tx3 := pricedTransaction(2, 21000, big.NewInt(30), key)
	if err := pool.AddRemote(tx3); err != nil {
		t.Error("error", "got", err)
	}

	tx1CancelWithLowerPrice := cancelTx(0, 21000, big.NewInt(20), sender, key)
	if err := pool.AddRemote(tx1CancelWithLowerPrice); err != nil {
		assert.Equal(t, ErrGasPriceBelowBaseFee, err)
	}
	tx2CancelWithSamePrice := cancelTx(1, 21000, big.NewInt(30), sender, key)
	if err := pool.AddRemote(tx2CancelWithSamePrice); err != nil {
		t.Error("error", "got", err)
	}
	tx3CancelWithExceedPrice := cancelTx(2, 21000, big.NewInt(40), sender, key)
	if err := pool.AddRemote(tx3CancelWithExceedPrice); err != nil {
		t.Error("error", "got", err)
	}
}

// TestDynamicFeeTransactionNotAcceptedWithLowerGasPrice tests that pool didn't accept the transaction which has gasFeeCap lower than baseFee.
func TestDynamicFeeTransactionNotAcceptedWithLowerGasPrice(t *testing.T) {
	t.Parallel()
	baseFee := big.NewInt(30)

	pool, key := setupTxPool()
	defer pool.Stop()
	pool.SetBaseFee(baseFee)

	testAddBalance(pool, crypto.PubkeyToAddress(key.PublicKey), big.NewInt(10000000000))

	// The gasFeeCap equal to baseFee and gasTipCap is lower than baseFee(ignored).
	tx := dynamicFeeTx(0, 21000, big.NewInt(20), big.NewInt(1), key)
	if err := pool.AddRemote(tx); err != ErrFeeCapBelowBaseFee {
		t.Error("error", "got", err)
	}
}

// TestTransactionNotAcceptedWithLowerGasPrice tests that pool didn't accept the transaction which has gasPrice lower than baseFee.
func TestTransactionNotAcceptedWithLowerGasPrice(t *testing.T) {
	t.Parallel()

	pool, key := setupTxPool()
	defer pool.Stop()

	baseFee := big.NewInt(30)
	pool.SetBaseFee(baseFee)
	testAddBalance(pool, crypto.PubkeyToAddress(key.PublicKey), big.NewInt(10000000000))

	tx := pricedTransaction(0, 21000, big.NewInt(20), key)
	if err := pool.AddRemote(tx); err != ErrGasPriceBelowBaseFee {
		t.Error("error", "got", err)
	}
}

// TestTransactionsPromoteFull is a test to check whether transactions in the queue are promoted to Pending
// by filtering them with gasPrice greater than or equal to baseFee and sorting them in nonce sequentially order.
// This test expected that all transactions in queue promoted pending.
func TestTransactionsPromoteFull(t *testing.T) {
	t.Parallel()

	pool, key := setupTxPool()
	defer pool.Stop()

	from := crypto.PubkeyToAddress(key.PublicKey)

	baseFee := big.NewInt(10)
	pool.SetBaseFee(baseFee)

	testAddBalance(pool, from, big.NewInt(1000000000))

	// Generate and queue a batch of transactions, both pending and queued
	txs := types.Transactions{}
	txs = append(txs, pricedTransaction(0, 100000, big.NewInt(50), key))
	txs = append(txs, pricedTransaction(1, 100000, big.NewInt(30), key))
	txs = append(txs, pricedTransaction(2, 100000, big.NewInt(30), key))
	txs = append(txs, pricedTransaction(3, 100000, big.NewInt(30), key))

	for _, tx := range txs {
		pool.enqueueTx(tx.Hash(), tx)
	}

	pool.promoteExecutables(nil)

	assert.Equal(t, pool.pending[from].Len(), 4)
	for i, tx := range txs {
		assert.True(t, reflect.DeepEqual(tx, pool.pending[from].txs.items[uint64(i)]))
	}
}

// TestTransactionsPromotePartial is a test to check whether transactions in the queue are promoted to Pending
// by filtering them with gasPrice greater than or equal to baseFee and sorting them in nonce sequentially order.
// This test expected that partially transaction in queue promoted pending.
func TestTransactionsPromotePartial(t *testing.T) {
	t.Parallel()

	pool, key := setupTxPool()
	defer pool.Stop()

	from := crypto.PubkeyToAddress(key.PublicKey)

	baseFee := big.NewInt(10)
	pool.SetBaseFee(baseFee)

	testAddBalance(pool, from, big.NewInt(1000000000))

	// Generate and queue a batch of transactions, both pending and queued
	txs := types.Transactions{}
	txs = append(txs, pricedTransaction(0, 100000, big.NewInt(50), key))
	txs = append(txs, pricedTransaction(1, 100000, big.NewInt(20), key))
	txs = append(txs, pricedTransaction(2, 100000, big.NewInt(20), key))
	txs = append(txs, pricedTransaction(3, 100000, big.NewInt(10), key))

	for _, tx := range txs {
		pool.enqueueTx(tx.Hash(), tx)
	}

	// set baseFee to 20.
	baseFee = big.NewInt(20)
	pool.gasPrice = baseFee

	pool.promoteExecutables(nil)

	assert.Equal(t, pool.pending[from].Len(), 3)
	assert.Equal(t, pool.queue[from].Len(), 1)

	// txs[0:2] should be promoted.
	for i := range 3 {
		assert.True(t, reflect.DeepEqual(txs[i], pool.pending[from].txs.items[uint64(i)]))
	}

	// txs[3] shouldn't be promoted.
	assert.True(t, reflect.DeepEqual(txs[3], pool.queue[from].txs.items[3]))
}

// TestTransactionsPromoteMultipleAccount is a test to check whether transactions in the queue are promoted to Pending
// by filtering them with gasPrice greater than or equal to baseFee and sorting them in nonce sequentially order.
// This test expected that all transactions in queue promoted pending.
func TestTransactionsPromoteMultipleAccount(t *testing.T) {
	t.Parallel()

	pool, _ := setupTxPool()
	defer pool.Stop()
	pool.SetBaseFee(big.NewInt(10))

	keys := make([]*ecdsa.PrivateKey, 3)
	froms := make([]common.Address, 3)
	for i := range 3 {
		keys[i], _ = crypto.GenerateKey()
		froms[i] = crypto.PubkeyToAddress(keys[i].PublicKey)
		testAddBalance(pool, froms[i], big.NewInt(1000000000))
	}

	txs := types.Transactions{}

	txs = append(txs, pricedTransaction(0, 100000, big.NewInt(50), keys[0])) // Pending
	txs = append(txs, pricedTransaction(1, 100000, big.NewInt(40), keys[0])) // Pending
	txs = append(txs, pricedTransaction(2, 100000, big.NewInt(30), keys[0])) // Pending
	txs = append(txs, pricedTransaction(3, 100000, big.NewInt(20), keys[0])) // Pending

	txs = append(txs, pricedTransaction(1, 100000, big.NewInt(10), keys[1])) // Only Queue

	txs = append(txs, pricedTransaction(0, 100000, big.NewInt(50), keys[2])) // Pending
	txs = append(txs, pricedTransaction(1, 100000, big.NewInt(30), keys[2])) // Pending
	txs = append(txs, pricedTransaction(2, 100000, big.NewInt(30), keys[2])) // Pending
	txs = append(txs, pricedTransaction(4, 100000, big.NewInt(10), keys[2])) // Queue

	for i := range 9 {
		pool.enqueueTx(txs[i].Hash(), txs[i])
	}

	pool.gasPrice = big.NewInt(20)

	pool.promoteExecutables(nil)

	assert.Equal(t, pool.pending[froms[0]].Len(), 4)

	assert.True(t, reflect.DeepEqual(txs[0], pool.pending[froms[0]].txs.items[uint64(0)]))
	assert.True(t, reflect.DeepEqual(txs[1], pool.pending[froms[0]].txs.items[uint64(1)]))
	assert.True(t, reflect.DeepEqual(txs[2], pool.pending[froms[0]].txs.items[uint64(2)]))
	assert.True(t, reflect.DeepEqual(txs[3], pool.pending[froms[0]].txs.items[uint64(3)]))

	assert.Equal(t, pool.queue[froms[1]].Len(), 1)
	assert.True(t, reflect.DeepEqual(txs[4], pool.queue[froms[1]].txs.items[1]))

	assert.Equal(t, pool.queue[froms[2]].Len(), 1)
	assert.Equal(t, pool.pending[froms[2]].Len(), 3)

	assert.True(t, reflect.DeepEqual(txs[5], pool.pending[froms[2]].txs.items[0]))
	assert.True(t, reflect.DeepEqual(txs[6], pool.pending[froms[2]].txs.items[1]))
	assert.True(t, reflect.DeepEqual(txs[7], pool.pending[froms[2]].txs.items[2]))
	assert.True(t, reflect.DeepEqual(txs[8], pool.queue[froms[2]].txs.items[4]))
}

// TestTransactionsDemotionMultipleAccount is a test if the transactions in pending are
// less than the gasPrice of the configured tx pool, check if they are demoted to the queue.
func TestTransactionsDemotionMultipleAccount(t *testing.T) {
	t.Parallel()

	pool, _ := setupTxPool()
	defer pool.Stop()
	pool.SetBaseFee(big.NewInt(10))

	keys := make([]*ecdsa.PrivateKey, 3)
	froms := make([]common.Address, 3)
	for i := range 3 {
		keys[i], _ = crypto.GenerateKey()
		froms[i] = crypto.PubkeyToAddress(keys[i].PublicKey)
		testAddBalance(pool, froms[i], big.NewInt(1000000000))
	}

	txs := types.Transactions{}

	txs = append(txs, pricedTransaction(0, 100000, big.NewInt(50), keys[0]))
	txs = append(txs, pricedTransaction(1, 100000, big.NewInt(40), keys[0]))
	txs = append(txs, pricedTransaction(2, 100000, big.NewInt(30), keys[0]))
	txs = append(txs, pricedTransaction(3, 100000, big.NewInt(20), keys[0]))

	txs = append(txs, pricedTransaction(0, 100000, big.NewInt(10), keys[1]))

	txs = append(txs, pricedTransaction(0, 100000, big.NewInt(50), keys[2]))
	txs = append(txs, pricedTransaction(1, 100000, big.NewInt(30), keys[2]))
	txs = append(txs, pricedTransaction(2, 100000, big.NewInt(30), keys[2]))
	txs = append(txs, pricedTransaction(3, 100000, big.NewInt(10), keys[2]))

	for i := range 9 {
		pool.enqueueTx(txs[i].Hash(), txs[i])
	}

	pool.promoteExecutables(nil)
	assert.Equal(t, 4, pool.pending[froms[0]].Len())
	assert.Equal(t, 1, pool.pending[froms[1]].Len())
	assert.Equal(t, 4, pool.pending[froms[2]].Len())
	// If gasPrice of txPool is set to 35, when demoteUnexecutables() is executed, it is saved for each transaction as shown below.
	// tx[0] : pending[from[0]]
	// tx[1] : pending[from[0]]
	// tx[2] : queue[from[0]]
	// tx[3] : queue[from[0]]

	// tx[4] : queue[from[1]]

	// tx[5] : pending[from[2]]
	// tx[6] : queue[from[2]]
	// tx[7] : queue[from[2]]
	// tx[7] : queue[from[2]]
	pool.SetBaseFee(big.NewInt(35))
	pool.demoteUnexecutables()

	assert.Equal(t, 2, pool.queue[froms[0]].Len())
	assert.Equal(t, 2, pool.pending[froms[0]].Len())

	assert.True(t, reflect.DeepEqual(txs[0], pool.pending[froms[0]].txs.items[uint64(0)]))
	assert.True(t, reflect.DeepEqual(txs[1], pool.pending[froms[0]].txs.items[uint64(1)]))
	assert.True(t, reflect.DeepEqual(txs[2], pool.queue[froms[0]].txs.items[uint64(2)]))
	assert.True(t, reflect.DeepEqual(txs[3], pool.queue[froms[0]].txs.items[uint64(3)]))

	assert.Equal(t, pool.queue[froms[1]].Len(), 1)
	assert.True(t, reflect.DeepEqual(txs[4], pool.queue[froms[1]].txs.items[0]))

	assert.Equal(t, pool.queue[froms[2]].Len(), 3)
	assert.Equal(t, pool.pending[froms[2]].Len(), 1)

	assert.True(t, reflect.DeepEqual(txs[5], pool.pending[froms[2]].txs.items[0]))
	assert.True(t, reflect.DeepEqual(txs[6], pool.queue[froms[2]].txs.items[1]))
	assert.True(t, reflect.DeepEqual(txs[7], pool.queue[froms[2]].txs.items[2]))
	assert.True(t, reflect.DeepEqual(txs[8], pool.queue[froms[2]].txs.items[3]))
}

// TestFeeDelegatedTransaction checks feeDelegatedValueTransfer logic on tx pool
// the case when sender = feePayer has been included
func TestFeeDelegatedTransaction(t *testing.T) {
	t.Parallel()

	pool, _ := setupTxPool()
	key, _ := crypto.GenerateKey()
	senderKey, _ := crypto.GenerateKey()
	feePayerKey, _ := crypto.GenerateKey()
	defer pool.Stop()

	testAddBalance(pool, crypto.PubkeyToAddress(senderKey.PublicKey), big.NewInt(60000))
	testAddBalance(pool, crypto.PubkeyToAddress(feePayerKey.PublicKey), big.NewInt(60000))

	tx := feeDelegatedTx(0, 40000, big.NewInt(1), big.NewInt(40000), senderKey, feePayerKey)

	if err := pool.AddRemote(tx); err != nil {
		t.Error("expected", "got", err)
	}

	testAddBalance(pool, crypto.PubkeyToAddress(key.PublicKey), big.NewInt(60000))

	// test on case when sender = feePayer
	// balance : 60k, tx.value : 40k, tx.fee : 40k
	tx1 := feeDelegatedTx(0, 40000, big.NewInt(1), big.NewInt(40000), key, key)

	// balance : 60k, tx.value : 10k, tx.fee : 40k
	tx2 := feeDelegatedTx(0, 40000, big.NewInt(1), big.NewInt(10000), key, key)

	if err := pool.AddRemote(tx1); err != ErrInsufficientFundsFrom {
		t.Error("expected", ErrInsufficientFundsFrom, "got", err)
	}

	if err := pool.AddRemote(tx2); err != nil {
		t.Error("expected", "got", err)
	}
}

func TestFeeDelegatedWithRatioTransaction(t *testing.T) {
	t.Parallel()

	pool, _ := setupTxPool()
	key, _ := crypto.GenerateKey()
	senderKey, _ := crypto.GenerateKey()
	feePayerKey, _ := crypto.GenerateKey()
	defer pool.Stop()

	testAddBalance(pool, crypto.PubkeyToAddress(senderKey.PublicKey), big.NewInt(100000))
	testAddBalance(pool, crypto.PubkeyToAddress(feePayerKey.PublicKey), big.NewInt(100000))

	// Sender balance : 100k, FeePayer balance : 100k tx.value : 50k, tx.fee : 100k, FeeRatio : 10%
	tx1 := feeDelegatedWithRatioTx(0, 100000, big.NewInt(1), big.NewInt(50000), senderKey, feePayerKey, 10)

	// Sender balance : 100k, FeePayer balance : 100k tx.value : 50k, tx.fee : 100k, FeeRatio : 70%
	tx2 := feeDelegatedWithRatioTx(0, 100000, big.NewInt(1), big.NewInt(50000), senderKey, feePayerKey, 70)

	// Sender balance : 100k, FeePayer balance : 100k tx.value : 50k, tx.fee : 110k, FeeRatio : 99%
	tx3 := feeDelegatedWithRatioTx(1, 110000, big.NewInt(1), big.NewInt(50000), senderKey, feePayerKey, 99)

	if err := pool.AddRemote(tx1); err != ErrInsufficientFundsFrom {
		t.Error("expected", ErrInsufficientFundsFrom, "got", err)
	}

	if err := pool.AddRemote(tx2); err != nil {
		t.Error("expected", "got", err)
	}

	if err := pool.AddRemote(tx3); err != ErrInsufficientFundsFeePayer {
		t.Error("expected", ErrInsufficientFundsFeePayer, "got", err)
	}

	testAddBalance(pool, crypto.PubkeyToAddress(key.PublicKey), big.NewInt(60000))

	// test on case when sender = feePayer
	// balance : 60k, tx.value : 40k, tx.fee : 40k, ratio : 30%
	tx4 := feeDelegatedWithRatioTx(0, 40000, big.NewInt(1), big.NewInt(40000), key, key, 30)

	// balance : 60k, tx.value : 10k, tx.fee : 40k, ratio : 30%
	tx5 := feeDelegatedWithRatioTx(0, 40000, big.NewInt(1), big.NewInt(10000), key, key, 30)

	if err := pool.AddRemote(tx4); err != ErrInsufficientFundsFrom {
		t.Error("expected", ErrInsufficientFundsFrom, "got", err)
	}

	if err := pool.AddRemote(tx5); err != nil {
		t.Error("expected", "got", err)
	}
}

func TestTransactionJournalingSortedByTime(t *testing.T) {
	t.Parallel()

	// Create a temporary file for the journal
	journal := t.TempDir()

	// Clean up the temporary file, we only need the path for now
	os.Remove(journal)

	// Create the pool to test the status retrievals with
	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}

	config := testTxPoolConfig
	config.Journal = journal

	pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})
	defer pool.Stop()

	// Create the test accounts to check various transaction statuses with
	keys := make([]*ecdsa.PrivateKey, 3)
	for i := range keys {
		keys[i], _ = crypto.GenerateKey()
		testAddBalance(pool, crypto.PubkeyToAddress(keys[i].PublicKey), big.NewInt(1000000))
	}
	// Generate and queue a batch of transactions, both pending and queued
	txs := types.Transactions{}

	txs = append(txs, pricedTransaction(0, 100000, big.NewInt(1), keys[0])) // Pending only
	txs = append(txs, pricedTransaction(0, 100000, big.NewInt(1), keys[1])) // Pending and queued
	txs = append(txs, pricedTransaction(2, 100000, big.NewInt(1), keys[1]))
	txs = append(txs, pricedTransaction(2, 100000, big.NewInt(1), keys[2])) // Queued only

	// Import the transaction locally and ensure they are correctly added
	pool.AddLocals(txs)

	// Execute rotate() to write transactions to file.
	pool.mu.Lock()
	if err := pool.journal.rotate(pool.local(), pool.signer); err != nil {
		t.Error("Failed to rotate local tx journal", "err", err)
	}
	pool.mu.Unlock()

	// Read a journal and load it.
	input, err := os.Open(pool.journal.path)
	if err != nil {
		t.Error(err)
	}
	defer input.Close()

	txsFromFile := make(types.Transactions, 4)
	stream := rlp.NewStream(input, 0)
	for i := range 4 {
		tx := new(types.Transaction)
		if err = stream.Decode(tx); err != nil {
			if err != io.EOF {
				t.Error(err)
			}

			break
		}
		txsFromFile[i] = tx
	}

	// Check whether transactions loaded from journal file is sorted by time
	for i, tx := range txsFromFile {
		assert.Equal(t, txs[i].Hash(), tx.Hash())
		assert.False(t, txs[i].Time().Equal(tx.Time()))
	}
}

// Test the transaction slots consumption is computed correctly
func TestTransactionSlotCount(t *testing.T) {
	t.Parallel()

	key, _ := crypto.GenerateKey()

	testcases := []struct {
		sizeOfTxData uint64
		nonce        uint64
		sizeOfSlot   int // expected result
	}{
		// smallTx: Check that an empty transaction consumes a single slot
		{0, 0, 1},
		// bigTx: Check that a large transaction consumes the correct number of slots
		{uint64(10 * txSlotSize), 0, 11},
	}
	for _, tc := range testcases {
		tx := pricedDataTransaction(tc.nonce, 0, big.NewInt(0), key, tc.sizeOfTxData)
		assert.Equal(t, tc.sizeOfSlot, numSlots(tx), "transaction slot count mismatch")
	}
}

// Benchmarks the speed of validating the contents of the pending queue of the
// transaction pool.
func BenchmarkPendingDemotion100(b *testing.B)   { benchmarkPendingDemotion(b, 100) }
func BenchmarkPendingDemotion1000(b *testing.B)  { benchmarkPendingDemotion(b, 1000) }
func BenchmarkPendingDemotion10000(b *testing.B) { benchmarkPendingDemotion(b, 10000) }

func benchmarkPendingDemotion(b *testing.B, size int) {
	// Add a batch of transactions to a pool one by one
	pool, key := setupTxPool()
	defer pool.Stop()

	account := crypto.PubkeyToAddress(key.PublicKey)
	testAddBalance(pool, account, big.NewInt(1000000))

	for i := range size {
		tx := transaction(uint64(i), 100000, key)
		pool.promoteTx(account, tx.Hash(), tx)
	}
	// Benchmark the speed of pool validation
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pool.demoteUnexecutables()
	}
}

// Benchmarks the speed of scheduling the contents of the future queue of the
// transaction pool.
func BenchmarkFuturePromotion100(b *testing.B)   { benchmarkFuturePromotion(b, 100) }
func BenchmarkFuturePromotion1000(b *testing.B)  { benchmarkFuturePromotion(b, 1000) }
func BenchmarkFuturePromotion10000(b *testing.B) { benchmarkFuturePromotion(b, 10000) }

func benchmarkFuturePromotion(b *testing.B, size int) {
	// Add a batch of transactions to a pool one by one
	pool, key := setupTxPool()
	defer pool.Stop()

	account := crypto.PubkeyToAddress(key.PublicKey)
	testAddBalance(pool, account, big.NewInt(1000000))

	for i := range size {
		tx := transaction(uint64(1+i), 100000, key)
		pool.enqueueTx(tx.Hash(), tx)
	}
	// Benchmark the speed of pool validation
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pool.promoteExecutables(nil)
	}
}

// Benchmarks the speed of iterative transaction insertion.
func BenchmarkPoolInsert(b *testing.B) {
	// Generate a batch of transactions to enqueue into the pool
	pool, key := setupTxPool()
	defer pool.Stop()

	account := crypto.PubkeyToAddress(key.PublicKey)
	testAddBalance(pool, account, big.NewInt(1000000))

	txs := make(types.Transactions, b.N)
	for i := 0; i < b.N; i++ {
		txs[i] = transaction(uint64(i), 100000, key)
	}
	// Benchmark importing the transactions into the queue
	b.ResetTimer()
	for _, tx := range txs {
		pool.AddRemote(tx)
	}
}

// Benchmarks the speed of batched transaction insertion.
func BenchmarkPoolBatchInsert100(b *testing.B)   { benchmarkPoolBatchInsert(b, 100) }
func BenchmarkPoolBatchInsert1000(b *testing.B)  { benchmarkPoolBatchInsert(b, 1000) }
func BenchmarkPoolBatchInsert10000(b *testing.B) { benchmarkPoolBatchInsert(b, 10000) }

func benchmarkPoolBatchInsert(b *testing.B, size int) {
	// Generate a batch of transactions to enqueue into the pool
	pool, key := setupTxPool()
	defer pool.Stop()

	account := crypto.PubkeyToAddress(key.PublicKey)
	testAddBalance(pool, account, big.NewInt(1000000))

	batches := make([]types.Transactions, b.N)
	for i := 0; i < b.N; i++ {
		batches[i] = make(types.Transactions, size)
		for j := range size {
			batches[i][j] = transaction(uint64(size*i+j), 100000, key)
		}
	}
	// Benchmark importing the transactions into the queue
	b.ResetTimer()
	for _, batch := range batches {
		pool.AddRemotes(batch)
	}
}

// TestEIP2681NonceMaxValue tests the EIP-2681 nonce max value validation
func TestEIP2681NonceMaxValue(t *testing.T) {
	t.Parallel()

	pool, key := setupTxPool()
	defer pool.Stop()

	from := crypto.PubkeyToAddress(key.PublicKey)
	testAddBalance(pool, from, big.NewInt(1000000000000000)) // 1 KAIA

	testcases := []struct {
		name          string
		nonce         uint64
		expectedError error
	}{
		// Test case 1: nonce = 2^64-1 (max uint64) should be rejected
		{"MaxNonceRejected", ^uint64(0), ErrNonceMax},
		// Test case 2: nonce = 2^64-2 should be accepted (just before max)
		{"MaxNonceMinusOneAccepted", ^uint64(0) - 1, nil},
		// Test case 3: nonce = 0 should be accepted (normal case)
		{"ZeroNonceAccepted", 0, nil},
	}
	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			testSetNonce(pool, from, 0)
			tx := transaction(tc.nonce, 100000, key)
			err := pool.AddRemote(tx)
			assert.Equal(t, tc.expectedError, err)
			if err == nil {
				// clean up
				pool.removeTx(tx.Hash(), false)
			}
		})
	}
}

// TestTxPool_GetBlobSidecarFromStorage tests the GetBlobSidecarFromStorage method
func TestTxPool_GetBlobSidecarFromStorage(t *testing.T) {
	t.Parallel()

	testcases := []struct {
		name        string
		setup       func(*testing.T) (*TxPool, *big.Int, int, *types.BlobTxSidecar)
		blockNum    *big.Int
		txIndex     int
		wantErr     bool
		errContains string
		verify      func(*testing.T, *types.BlobTxSidecar, *types.BlobTxSidecar)
	}{
		{
			name: "blobStorage is nil",
			setup: func(t *testing.T) (*TxPool, *big.Int, int, *types.BlobTxSidecar) {
				// Create TxPool without BlobStorageConfig (blobStorage will be nil)
				statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
				blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
				config := testTxPoolConfig
				config.BlobStorageConfig = nil // Explicitly set to nil
				pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})
				return pool, big.NewInt(1000), 0, nil
			},
			blockNum:    big.NewInt(1000),
			txIndex:     0,
			wantErr:     true,
			errContains: "blob storage not initialized",
		},
		{
			name: "success - retrieve saved sidecar",
			setup: func(t *testing.T) (*TxPool, *big.Int, int, *types.BlobTxSidecar) {
				// Create TxPool with BlobStorageConfig
				tmpDir := t.TempDir()
				statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
				blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
				config := testTxPoolConfig
				blobConfig := DefaultBlobStorageConfig(tmpDir)
				config.BlobStorageConfig = &blobConfig
				pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})

				// Save a sidecar
				blockNum := big.NewInt(2000)
				txIndex := 1
				originalSidecar := createTestSidecar(t, 2)
				err := pool.blobStorage.Save(blockNum, txIndex, originalSidecar)
				require.NoError(t, err)

				return pool, blockNum, txIndex, originalSidecar
			},
			blockNum: big.NewInt(2000),
			txIndex:  1,
			wantErr:  false,
			verify: func(t *testing.T, original, retrieved *types.BlobTxSidecar) {
				require.NotNil(t, retrieved)
				assert.Equal(t, original.Version, retrieved.Version)
				assert.Equal(t, len(original.Blobs), len(retrieved.Blobs))
				assert.Equal(t, len(original.Commitments), len(retrieved.Commitments))
				assert.Equal(t, len(original.Proofs), len(retrieved.Proofs))

				for i := range original.Blobs {
					assert.Equal(t, original.Blobs[i], retrieved.Blobs[i])
					assert.Equal(t, original.Commitments[i], retrieved.Commitments[i])
					assert.Equal(t, original.Proofs[i], retrieved.Proofs[i])
				}
			},
		},
		{
			name: "blockNumber is nil",
			setup: func(t *testing.T) (*TxPool, *big.Int, int, *types.BlobTxSidecar) {
				tmpDir := t.TempDir()
				statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
				blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
				config := testTxPoolConfig
				blobConfig := DefaultBlobStorageConfig(tmpDir)
				config.BlobStorageConfig = &blobConfig
				pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})
				return pool, nil, 0, nil
			},
			blockNum:    nil,
			txIndex:     0,
			wantErr:     true,
			errContains: "block number is nil",
		},
		{
			name: "file not found",
			setup: func(t *testing.T) (*TxPool, *big.Int, int, *types.BlobTxSidecar) {
				tmpDir := t.TempDir()
				statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
				blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
				config := testTxPoolConfig
				blobConfig := DefaultBlobStorageConfig(tmpDir)
				config.BlobStorageConfig = &blobConfig
				pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})
				return pool, big.NewInt(9999), 99, nil
			},
			blockNum:    big.NewInt(9999),
			txIndex:     99,
			wantErr:     true,
			errContains: "blob file not found",
		},
		{
			name: "multiple sidecars - retrieve correct one",
			setup: func(t *testing.T) (*TxPool, *big.Int, int, *types.BlobTxSidecar) {
				tmpDir := t.TempDir()
				statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
				blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
				config := testTxPoolConfig
				blobConfig := DefaultBlobStorageConfig(tmpDir)
				config.BlobStorageConfig = &blobConfig
				pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})

				// Save multiple sidecars with different blockNum and txIndex
				sidecar1 := createTestSidecar(t, 1)
				sidecar2 := createTestSidecar(t, 2)
				sidecar3 := createTestSidecar(t, 3)

				err := pool.blobStorage.Save(big.NewInt(1000), 0, sidecar1)
				require.NoError(t, err)
				err = pool.blobStorage.Save(big.NewInt(1000), 1, sidecar2)
				require.NoError(t, err)
				err = pool.blobStorage.Save(big.NewInt(2000), 0, sidecar3)
				require.NoError(t, err)

				// Return pool and parameters to retrieve sidecar2
				return pool, big.NewInt(1000), 1, sidecar2
			},
			blockNum: big.NewInt(1000),
			txIndex:  1,
			wantErr:  false,
			verify: func(t *testing.T, original, retrieved *types.BlobTxSidecar) {
				require.NotNil(t, retrieved)
				assert.Equal(t, original.Version, retrieved.Version)
				assert.Equal(t, len(original.Blobs), len(retrieved.Blobs))
				// Verify it's sidecar2 (2 blobs) and not sidecar1 (1 blob) or sidecar3 (3 blobs)
				assert.Equal(t, 2, len(retrieved.Blobs))
			},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			pool, expectedBlockNum, expectedTxIndex, expectedSidecar := tc.setup(t)
			if pool != nil {
				defer pool.Stop()
			}

			// Use provided blockNum and txIndex, or fall back to expected values
			blockNum := tc.blockNum
			if blockNum == nil {
				blockNum = expectedBlockNum
			}
			txIndex := tc.txIndex
			if txIndex == 0 && expectedTxIndex != 0 {
				txIndex = expectedTxIndex
			}

			retrievedSidecar, err := pool.GetBlobSidecarFromStorage(blockNum, txIndex)
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.errContains)
			} else {
				require.NoError(t, err)
				if tc.verify != nil && expectedSidecar != nil {
					tc.verify(t, expectedSidecar, retrievedSidecar)
				}
			}
		})
	}
}

func TestTxPool_sendMissingBlobSidecar(t *testing.T) {
	t.Parallel()

	// successful send
	t.Run("successful send", func(t *testing.T) {
		pool, _ := setupTxPool()
		defer pool.Stop()

		sidecar := &MissingBlobSidecar{
			BlockNum: big.NewInt(1000),
			TxIndex:  0,
			TxHash:   common.Hash{0x01, 0x02, 0x03},
		}

		ch := pool.SubscribeMissingBlobSidecars()
		pool.sendMissingBlobSidecar(sidecar)

		select {
		case received := <-ch:
			assert.Equal(t, sidecar.BlockNum, received.BlockNum)
			assert.Equal(t, sidecar.TxIndex, received.TxIndex)
			assert.Equal(t, sidecar.TxHash, received.TxHash)
		case <-time.After(time.Second):
			t.Fatal("timeout waiting for sidecar")
		}
	})

	// channel full drops notification
	t.Run("channel full drops notification", func(t *testing.T) {
		pool, _ := setupTxPool()
		defer pool.Stop()

		ch := pool.SubscribeMissingBlobSidecars()

		// fill channel
		for i := range missingBlobSidecarsChSize {
			sidecar := &MissingBlobSidecar{
				BlockNum: big.NewInt(int64(i)),
				TxIndex:  i,
				TxHash:   common.Hash{byte(i)},
			}
			pool.sendMissingBlobSidecar(sidecar)
		}

		// send extra sidecar (should be dropped)
		extraSidecar := &MissingBlobSidecar{
			BlockNum: big.NewInt(9999),
			TxIndex:  9999,
			TxHash:   common.Hash{0xFF},
		}
		pool.sendMissingBlobSidecar(extraSidecar)

		// read all data from channel
		receivedCount := 0
		for range missingBlobSidecarsChSize {
			select {
			case <-ch:
				receivedCount++
			case <-time.After(100 * time.Millisecond):
				break
			}
		}

		assert.Equal(t, missingBlobSidecarsChSize, receivedCount)

		// extra sidecar should not be sent
		select {
		case received := <-ch:
			assert.NotEqual(t, extraSidecar.TxHash, received.TxHash, "extra sidecar should be dropped")
		case <-time.After(100 * time.Millisecond):
			// channel should be empty
		}
	})
}

func TestTxPool_SubscribeMissingBlobSidecars(t *testing.T) {
	t.Parallel()

	// channel should be readable
	t.Run("returns read-only channel", func(t *testing.T) {
		pool, _ := setupTxPool()
		defer pool.Stop()

		ch := pool.SubscribeMissingBlobSidecars()
		// verify channel is read-only by type assertion
		var readOnlyCh <-chan *MissingBlobSidecar = ch
		require.NotNil(t, readOnlyCh, "channel should be readable")
		// should be writable at compile time
	})

	// receives events through channel
	t.Run("receives events through channel", func(t *testing.T) {
		pool, _ := setupTxPool()
		defer pool.Stop()

		ch := pool.SubscribeMissingBlobSidecars()

		sidecar := &MissingBlobSidecar{
			BlockNum: big.NewInt(1000),
			TxIndex:  5,
			TxHash:   common.Hash{0x01, 0x02, 0x03},
		}

		pool.sendMissingBlobSidecar(sidecar)

		select {
		case received := <-ch:
			assert.Equal(t, sidecar.BlockNum, received.BlockNum, "BlockNum should match")
			assert.Equal(t, sidecar.TxIndex, received.TxIndex, "TxIndex should match")
			assert.Equal(t, sidecar.TxHash, received.TxHash, "TxHash should match")
		case <-time.After(time.Second):
			t.Fatal("timeout waiting for sidecar event")
		}
	})
}

func TestTxPool_SaveBlobSidecar(t *testing.T) {
	t.Parallel()

	testcases := []struct {
		name          string
		setup         func(*testing.T) (*TxPool, *testBlockChain, *types.Transaction, *types.BlobTxSidecar, *big.Int, int, common.Hash)
		expectedError string
		verify        func(*testing.T, *TxPool, *big.Int, int, *types.BlobTxSidecar)
	}{
		{
			name: "success-save-blob-sidecar",
			setup: func(t *testing.T) (*TxPool, *testBlockChain, *types.Transaction, *types.BlobTxSidecar, *big.Int, int, common.Hash) {
				pool, blockchain, key, _ := setupTxPoolWithBlobStorage(t)
				blockchain.txLookupBlockNum = 1000
				blockchain.txLookupIndex = 2
				blockNum := big.NewInt(1000)
				txIndex := 2

				// Create a blob transaction
				tx := blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), big.NewInt(10), key, 1, nil)
				txHash := tx.Hash()

				// Get the sidecar from the transaction
				sidecar := tx.BlobTxSidecar()
				require.NotNil(t, sidecar, "sidecar should not be nil")

				// Add transaction to blockchain
				blockchain.addTransaction(tx)

				return pool, blockchain, tx, sidecar, blockNum, txIndex, txHash
			},
			expectedError: "",
			verify: func(t *testing.T, pool *TxPool, blockNum *big.Int, txIndex int, expectedSidecar *types.BlobTxSidecar) {
				// Verify the sidecar was saved by retrieving it
				savedSidecar, err := pool.GetBlobSidecarFromStorage(blockNum, txIndex)
				require.NoError(t, err)
				require.NotNil(t, savedSidecar)
				assert.Equal(t, len(expectedSidecar.Blobs), len(savedSidecar.Blobs))
				assert.Equal(t, len(expectedSidecar.Commitments), len(savedSidecar.Commitments))
			},
		},
		{
			name: "error-blob-storage-not-initialized",
			setup: func(t *testing.T) (*TxPool, *testBlockChain, *types.Transaction, *types.BlobTxSidecar, *big.Int, int, common.Hash) {
				// Create TxPool without BlobStorageConfig
				statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
				blockchain := &testBlockChain{
					statedb:       statedb,
					gasLimit:      10000000,
					chainHeadFeed: new(event.Feed),
					txMap:         make(map[common.Hash]*types.Transaction),
				}
				config := testTxPoolConfig
				config.BlobStorageConfig = nil
				key, _ := crypto.GenerateKey()
				statedb.SetBalance(crypto.PubkeyToAddress(key.PublicKey), new(big.Int).SetUint64(params.KAIA))
				pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})

				tx := blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), big.NewInt(10), key, 1, nil)
				sidecar := tx.BlobTxSidecar()
				blockchain.addTransaction(tx)

				return pool, blockchain, tx, sidecar, big.NewInt(1000), 0, tx.Hash()
			},
			expectedError: "blob storage not initialized",
		},
		{
			name: "error-sidecar-nil",
			setup: func(t *testing.T) (*TxPool, *testBlockChain, *types.Transaction, *types.BlobTxSidecar, *big.Int, int, common.Hash) {
				pool, blockchain, key, _ := setupTxPoolWithBlobStorage(t)
				tx := blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), big.NewInt(10), key, 1, nil)
				blockchain.addTransaction(tx)

				return pool, blockchain, tx, nil, big.NewInt(1000), 0, tx.Hash()
			},
			expectedError: "sidecar is nil",
		},
		{
			name: "error-tx-not-found",
			setup: func(t *testing.T) (*TxPool, *testBlockChain, *types.Transaction, *types.BlobTxSidecar, *big.Int, int, common.Hash) {
				pool, blockchain, key, _ := setupTxPoolWithBlobStorage(t)
				tx := blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), big.NewInt(10), key, 1, nil)
				sidecar := tx.BlobTxSidecar()
				// Don't add transaction to blockchain

				return pool, blockchain, tx, sidecar, big.NewInt(1000), 0, tx.Hash()
			},
			expectedError: "tx not found",
		},
		{
			name: "error-tx-not-blob-transaction",
			setup: func(t *testing.T) (*TxPool, *testBlockChain, *types.Transaction, *types.BlobTxSidecar, *big.Int, int, common.Hash) {
				pool, blockchain, key, _ := setupTxPoolWithBlobStorage(t)
				// Create a regular transaction (not a blob transaction)
				tx := transaction(0, 100000, key)
				blockchain.addTransaction(tx)

				// Create a sidecar for testing (even though tx is not a blob tx)
				sidecar := createTestSidecar(t, 1)

				return pool, blockchain, tx, sidecar, big.NewInt(1000), 0, tx.Hash()
			},
			expectedError: "tx is not a blob transaction",
		},
		{
			name: "error-blob-commitment-hash-mismatch",
			setup: func(t *testing.T) (*TxPool, *testBlockChain, *types.Transaction, *types.BlobTxSidecar, *big.Int, int, common.Hash) {
				pool, blockchain, key, _ := setupTxPoolWithBlobStorage(t)
				// Create a blob transaction with 1 blob
				tx := blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), big.NewInt(10), key, 1, nil)
				blockchain.addTransaction(tx)

				// Create a sidecar with mismatched commitment (different blob)
				mismatchedSidecar := createTestSidecar(t, 1)

				return pool, blockchain, tx, mismatchedSidecar, big.NewInt(1000), 0, tx.Hash()
			},
			expectedError: "mismatches transaction",
		},
		{
			name: "error-blob-storage-save-failed",
			setup: func(t *testing.T) (*TxPool, *testBlockChain, *types.Transaction, *types.BlobTxSidecar, *big.Int, int, common.Hash) {
				// Create TxPool with blob storage path that points to a file (not a directory)
				// This will cause MkdirAll to fail when trying to create subdirectories
				tmpDir := t.TempDir()
				// Create a file in the temp dir
				filePath := filepath.Join(tmpDir, "notadir")
				file, err := os.Create(filePath)
				require.NoError(t, err)
				file.Close()

				statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
				blockchain := &testBlockChain{
					statedb:       statedb,
					gasLimit:      10000000,
					chainHeadFeed: new(event.Feed),
					txMap:         make(map[common.Hash]*types.Transaction),
				}
				config := testTxPoolConfig
				// Use the file path as BaseDir - this will cause directory creation to fail
				config.BlobStorageConfig = &BlobStorageConfig{
					BaseDir:   filePath,
					Retention: 21 * 24 * time.Hour,
				}
				key, _ := crypto.GenerateKey()
				statedb.SetBalance(crypto.PubkeyToAddress(key.PublicKey), new(big.Int).SetUint64(params.KAIA))
				pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})

				tx := blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), big.NewInt(10), key, 1, nil)
				sidecar := tx.BlobTxSidecar()
				blockchain.addTransaction(tx)

				return pool, blockchain, tx, sidecar, big.NewInt(1000), 0, tx.Hash()
			},
			expectedError: "failed to create blob directory",
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			pool, _, _, sidecar, expBlockNum, expTxIndex, txHash := tc.setup(t)
			if pool != nil {
				defer pool.Stop()
			}

			err := pool.SaveBlobSidecar(txHash, sidecar)

			if tc.expectedError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.expectedError)
			} else {
				require.NoError(t, err)
				if tc.verify != nil {
					tc.verify(t, pool, expBlockNum, expTxIndex, sidecar)
				}
			}
		})
	}
}

// createTestBlock creates a test block with the given parameters
func createTestBlock(blockNumber *big.Int, timestamp *big.Int, txs types.Transactions) *types.Block {
	header := &types.Header{
		ParentHash:  common.Hash{0x01},
		Root:        common.Hash{0x02},
		TxHash:      common.Hash{0x03},
		ReceiptHash: common.Hash{0x04},
		Bloom:       types.Bloom{},
		BlockScore:  big.NewInt(1),
		Number:      new(big.Int).Set(blockNumber),
		GasUsed:     0,
		Time:        new(big.Int).Set(timestamp),
		TimeFoS:     0,
		Extra:       nil,
		Governance:  nil,
	}
	return types.NewBlock(header, txs, nil)
}

func TestTxPool_saveAndPruneBlobStorage(t *testing.T) {
	t.Parallel()

	testcases := []struct {
		name   string
		setup  func(*testing.T) (*TxPool, *types.Block)
		verify func(*testing.T, *TxPool, *types.Block)
	}{
		{
			name: "blobStorage is nil - early return",
			setup: func(t *testing.T) (*TxPool, *types.Block) {
				statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
				blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
				config := testTxPoolConfig
				config.BlobStorageConfig = nil // blobStorage will be nil
				pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})

				block := createTestBlock(big.NewInt(1000), big.NewInt(time.Now().Unix()), nil)
				return pool, block
			},
			verify: func(t *testing.T, pool *TxPool, block *types.Block) {
				// Function should return early without error
				pool.saveAndPruneBlobStorage(block)
				time.Sleep(10 * time.Millisecond)
				// Verify blobStorage is nil
				require.Nil(t, pool.blobStorage)
			},
		},
		{
			name: "newHead is nil - early return",
			setup: func(t *testing.T) (*TxPool, *types.Block) {
				tmpDir := t.TempDir()
				statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
				blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
				config := testTxPoolConfig
				blobConfig := DefaultBlobStorageConfig(tmpDir)
				config.BlobStorageConfig = &blobConfig
				pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})

				return pool, nil
			},
			verify: func(t *testing.T, pool *TxPool, block *types.Block) {
				// Function should return early without error
				pool.saveAndPruneBlobStorage(block)
				// No assertions needed - just verify no panic
			},
		},
		{
			name: "block too old - early return",
			setup: func(t *testing.T) (*TxPool, *types.Block) {
				tmpDir := t.TempDir()
				statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
				blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
				config := testTxPoolConfig
				blobConfig := DefaultBlobStorageConfig(tmpDir)
				blobConfig.Retention = 10 * time.Second
				config.BlobStorageConfig = &blobConfig
				pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})

				// Create some old bucket directories to test pruning
				pool.blobStorage.Save(big.NewInt(100), 0, createTestSidecar(t, 1))

				// Create a block that is older than retention period
				oldTimestamp := big.NewInt(time.Now().Add(-25 * time.Hour).Unix())
				block := createTestBlock(big.NewInt(2000), oldTimestamp, nil)
				return pool, block
			},
			verify: func(t *testing.T, pool *TxPool, block *types.Block) {
				// Function should return early without processing
				pool.saveAndPruneBlobStorage(block)
				time.Sleep(10 * time.Millisecond)
				// Verify sidecar is not pruned
				sidecar, err := pool.GetBlobSidecarFromStorage(big.NewInt(100), 0)
				require.NoError(t, err)
				require.NotNil(t, sidecar)
			},
		},
		{
			name: "prune called at BLOCKS_PER_BUCKET multiple",
			setup: func(t *testing.T) (*TxPool, *types.Block) {
				tmpDir := t.TempDir()
				statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
				blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
				config := testTxPoolConfig
				blobConfig := DefaultBlobStorageConfig(tmpDir)
				blobConfig.Retention = 10 * time.Second
				config.BlobStorageConfig = &blobConfig
				pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})

				// Create some old bucket directories to test pruning
				pool.blobStorage.Save(big.NewInt(100), 0, createTestSidecar(t, 1))

				// Block number is BLOCKS_PER_BUCKET (2000)
				block := createTestBlock(big.NewInt(2000), big.NewInt(time.Now().Unix()), nil)
				return pool, block
			},
			verify: func(t *testing.T, pool *TxPool, block *types.Block) {
				pool.saveAndPruneBlobStorage(block)
				time.Sleep(10 * time.Millisecond)
				// Prune should be called, but since retention is 21 days and block is 1000,
				sidecar, err := pool.GetBlobSidecarFromStorage(big.NewInt(100), 0)
				require.Error(t, err)
				require.Nil(t, sidecar)
			},
		},
		{
			name: "prune not called at non-BLOCKS_PER_BUCKET multiple",
			setup: func(t *testing.T) (*TxPool, *types.Block) {
				tmpDir := t.TempDir()
				statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
				blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
				config := testTxPoolConfig
				blobConfig := DefaultBlobStorageConfig(tmpDir)
				blobConfig.Retention = 10 * time.Second
				config.BlobStorageConfig = &blobConfig
				pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})

				// Create a sidecar to test pruning
				pool.blobStorage.Save(big.NewInt(100), 0, createTestSidecar(t, 1))

				// Block number is not BLOCKS_PER_BUCKET multiple (2001)
				block := createTestBlock(big.NewInt(2001), big.NewInt(time.Now().Unix()), nil)
				return pool, block
			},
			verify: func(t *testing.T, pool *TxPool, block *types.Block) {
				pool.saveAndPruneBlobStorage(block)
				time.Sleep(10 * time.Millisecond)
				// Prune should not be called for non-multiple blocks
				sidecar, err := pool.GetBlobSidecarFromStorage(big.NewInt(100), 0)
				require.NoError(t, err)
				require.NotNil(t, sidecar)
			},
		},
		{
			name: "save blob sidecar from transaction",
			setup: func(t *testing.T) (*TxPool, *types.Block) {
				tmpDir := t.TempDir()
				statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
				blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
				config := testTxPoolConfig
				blobConfig := DefaultBlobStorageConfig(tmpDir)
				config.BlobStorageConfig = &blobConfig
				pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})

				// Create blob transaction with sidecar
				key, _ := crypto.GenerateKey()
				tx := blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), big.NewInt(100), key, 1, nil)
				block := createTestBlock(big.NewInt(1000), big.NewInt(time.Now().Unix()), types.Transactions{tx})
				return pool, block
			},
			verify: func(t *testing.T, pool *TxPool, block *types.Block) {
				pool.saveAndPruneBlobStorage(block)
				time.Sleep(10 * time.Millisecond)
				// Verify sidecar was saved
				savedSidecar, err := pool.GetBlobSidecarFromStorage(block.Number(), 0)
				require.NoError(t, err)
				require.NotNil(t, savedSidecar)
				assert.Equal(t, types.BlobSidecarVersion1, savedSidecar.Version)
			},
		},
		{
			name: "save blob sidecar from pool when not in transaction",
			setup: func(t *testing.T) (*TxPool, *types.Block) {
				tmpDir := t.TempDir()
				statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
				blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
				config := testTxPoolConfig
				blobConfig := DefaultBlobStorageConfig(tmpDir)
				config.BlobStorageConfig = &blobConfig
				pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})

				// Create blob transaction and add to pool
				key, _ := crypto.GenerateKey()
				addr := crypto.PubkeyToAddress(key.PublicKey)
				testAddBalance(pool, addr, big.NewInt(params.KAIA))
				txWithSidecar := blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), big.NewInt(100), key, 1, nil)
				require.NoError(t, pool.AddLocal(txWithSidecar))

				// Create block with transaction without sidecar
				txWithoutSidecar := txWithSidecar.WithoutBlobTxSidecar()
				block := createTestBlock(big.NewInt(1000), big.NewInt(time.Now().Unix()), types.Transactions{txWithoutSidecar})
				return pool, block
			},
			verify: func(t *testing.T, pool *TxPool, block *types.Block) {
				pool.saveAndPruneBlobStorage(block)
				time.Sleep(10 * time.Millisecond)
				// Verify sidecar was saved from pool
				savedSidecar, err := pool.GetBlobSidecarFromStorage(block.Number(), 0)
				require.NoError(t, err)
				require.NotNil(t, savedSidecar)
				assert.Equal(t, types.BlobSidecarVersion1, savedSidecar.Version)
			},
		},
		{
			name: "send missing blob sidecar when not found",
			setup: func(t *testing.T) (*TxPool, *types.Block) {
				tmpDir := t.TempDir()
				statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
				blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
				config := testTxPoolConfig
				blobConfig := DefaultBlobStorageConfig(tmpDir)
				config.BlobStorageConfig = &blobConfig
				pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})

				// Create blob transaction without sidecar and not in pool
				key, _ := crypto.GenerateKey()
				txWithoutSidecar := blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), big.NewInt(100), key, 1, nil).WithoutBlobTxSidecar()
				block := createTestBlock(big.NewInt(1000), big.NewInt(time.Now().Unix()), types.Transactions{txWithoutSidecar})
				return pool, block
			},
			verify: func(t *testing.T, pool *TxPool, block *types.Block) {
				ch := pool.SubscribeMissingBlobSidecars()
				pool.saveAndPruneBlobStorage(block)
				time.Sleep(10 * time.Millisecond)

				// Verify missing blob sidecar was sent
				select {
				case missing := <-ch:
					assert.Equal(t, block.Number(), missing.BlockNum)
					assert.Equal(t, 0, missing.TxIndex)
					assert.Equal(t, block.Transactions()[0].Hash(), missing.TxHash)
				case <-time.After(time.Second):
					t.Fatal("timeout waiting for missing blob sidecar")
				}
			},
		},
		{
			name: "skip non-blob transactions",
			setup: func(t *testing.T) (*TxPool, *types.Block) {
				tmpDir := t.TempDir()
				statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
				blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
				config := testTxPoolConfig
				blobConfig := DefaultBlobStorageConfig(tmpDir)
				config.BlobStorageConfig = &blobConfig
				pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})

				// Create regular transaction (not blob)
				key, _ := crypto.GenerateKey()
				tx := transaction(0, 100000, key)
				block := createTestBlock(big.NewInt(1000), big.NewInt(time.Now().Unix()), types.Transactions{tx})
				return pool, block
			},
			verify: func(t *testing.T, pool *TxPool, block *types.Block) {
				pool.saveAndPruneBlobStorage(block)
				time.Sleep(10 * time.Millisecond)

				// Verify no sidecar was saved (non-blob transaction)
				_, err := pool.GetBlobSidecarFromStorage(block.Number(), 0)
				require.Error(t, err)
				assert.Contains(t, err.Error(), "blob file not found")
			},
		},
		{
			name: "multiple blob transactions",
			setup: func(t *testing.T) (*TxPool, *types.Block) {
				tmpDir := t.TempDir()
				statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
				blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
				config := testTxPoolConfig
				blobConfig := DefaultBlobStorageConfig(tmpDir)
				config.BlobStorageConfig = &blobConfig
				pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})

				// Create multiple blob transactions
				key1, _ := crypto.GenerateKey()
				key2, _ := crypto.GenerateKey()
				tx1 := blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), big.NewInt(100), key1, 1, nil)
				tx2 := blobTransaction(1, 100000, big.NewInt(1000), big.NewInt(100), big.NewInt(100), key2, 2, nil)
				block := createTestBlock(big.NewInt(1000), big.NewInt(time.Now().Unix()), types.Transactions{tx1, tx2})
				return pool, block
			},
			verify: func(t *testing.T, pool *TxPool, block *types.Block) {
				pool.saveAndPruneBlobStorage(block)
				time.Sleep(10 * time.Millisecond)

				// Verify both sidecars were saved
				sidecar1, err1 := pool.GetBlobSidecarFromStorage(block.Number(), 0)
				require.NoError(t, err1)
				assert.Equal(t, 1, len(sidecar1.Blobs))

				sidecar2, err2 := pool.GetBlobSidecarFromStorage(block.Number(), 1)
				require.NoError(t, err2)
				assert.Equal(t, 2, len(sidecar2.Blobs))
			},
		},
		{
			name: "mixed blob and non-blob transactions",
			setup: func(t *testing.T) (*TxPool, *types.Block) {
				tmpDir := t.TempDir()
				statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
				blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
				config := testTxPoolConfig
				blobConfig := DefaultBlobStorageConfig(tmpDir)
				config.BlobStorageConfig = &blobConfig
				pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})

				// Create mixed transactions
				key1, _ := crypto.GenerateKey()
				key2, _ := crypto.GenerateKey()
				tx1 := transaction(0, 100000, key1) // regular transaction
				tx2 := blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), big.NewInt(100), key2, 1, nil)
				block := createTestBlock(big.NewInt(1000), big.NewInt(time.Now().Unix()), types.Transactions{tx1, tx2})
				return pool, block
			},
			verify: func(t *testing.T, pool *TxPool, block *types.Block) {
				pool.saveAndPruneBlobStorage(block)
				time.Sleep(10 * time.Millisecond)

				// Verify only blob transaction sidecar was saved (at index 1)
				_, err0 := pool.GetBlobSidecarFromStorage(block.Number(), 0)
				require.Error(t, err0) // tx0 is not blob

				sidecar1, err1 := pool.GetBlobSidecarFromStorage(block.Number(), 1)
				require.NoError(t, err1)
				assert.Equal(t, 1, len(sidecar1.Blobs))
			},
		},
		{
			name: "transaction sidecar takes priority over pool",
			setup: func(t *testing.T) (*TxPool, *types.Block) {
				tmpDir := t.TempDir()
				statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
				blockchain := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
				config := testTxPoolConfig
				blobConfig := DefaultBlobStorageConfig(tmpDir)
				config.BlobStorageConfig = &blobConfig
				pool := NewTxPool(config, params.TestChainConfig, blockchain, &dummyGovModule{chainConfig: params.TestChainConfig})

				// Create blob transaction and add to pool
				key, _ := crypto.GenerateKey()
				addr := crypto.PubkeyToAddress(key.PublicKey)
				testAddBalance(pool, addr, big.NewInt(params.KAIA))
				txWithSidecar1 := blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), big.NewInt(100), key, 1, nil)
				require.NoError(t, pool.AddLocal(txWithSidecar1))

				// Create block with transaction that has different sidecar (2 blobs)
				txWithSidecar2 := blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), big.NewInt(100), key, 2, nil)
				block := createTestBlock(big.NewInt(1000), big.NewInt(time.Now().Unix()), types.Transactions{txWithSidecar2})
				return pool, block
			},
			verify: func(t *testing.T, pool *TxPool, block *types.Block) {
				pool.saveAndPruneBlobStorage(block)
				time.Sleep(10 * time.Millisecond)

				// Verify transaction's sidecar (2 blobs) was saved, not pool's (1 blob)
				savedSidecar, err := pool.GetBlobSidecarFromStorage(block.Number(), 0)
				require.NoError(t, err)
				assert.Equal(t, 2, len(savedSidecar.Blobs), "transaction sidecar should take priority")
			},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			pool, block := tc.setup(t)
			if pool != nil {
				defer pool.Stop()
			}
			tc.verify(t, pool, block)
		})
	}
}

// TestTxPool_saveAndPruneBlobStorage_inlineSidecarValidation verifies that a
// block's inline blob sidecar is persisted only when it matches the tx's blob
// hashes; an invalid one is discarded and refetched through the validated path.
func TestTxPool_saveAndPruneBlobStorage_inlineSidecarValidation(t *testing.T) {
	t.Parallel()

	newPool := func(t *testing.T) *TxPool {
		statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
		bc := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
		config := testTxPoolConfig
		blobConfig := DefaultBlobStorageConfig(t.TempDir())
		config.BlobStorageConfig = &blobConfig
		return NewTxPool(config, params.TestChainConfig, bc, &dummyGovModule{chainConfig: params.TestChainConfig})
	}

	t.Run("invalid inline sidecar is not persisted", func(t *testing.T) {
		pool := newPool(t)
		defer pool.Stop()

		key, _ := crypto.GenerateKey()
		// blob hashes commit to the original commitment; corrupt the attached
		// sidecar so it no longer matches.
		tx := blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), big.NewInt(100), key, 1,
			func(sc *types.BlobTxSidecar) { sc.Commitments[0][0] ^= 0x01 })
		block := createTestBlock(big.NewInt(1000), big.NewInt(time.Now().Unix()), types.Transactions{tx})

		ch := pool.SubscribeMissingBlobSidecars()
		pool.saveAndPruneBlobStorage(block)
		time.Sleep(10 * time.Millisecond)

		// not persisted
		_, err := pool.GetBlobSidecarFromStorage(block.Number(), 0)
		require.Error(t, err)

		// falls through to the validated fetch path
		select {
		case missing := <-ch:
			assert.Equal(t, block.Number(), missing.BlockNum)
			assert.Equal(t, 0, missing.TxIndex)
			assert.Equal(t, tx.Hash(), missing.TxHash)
		case <-time.After(time.Second):
			t.Fatal("expected a missing blob sidecar request after discarding the invalid one")
		}
	})

	t.Run("valid inline sidecar is persisted", func(t *testing.T) {
		pool := newPool(t)
		defer pool.Stop()

		key, _ := crypto.GenerateKey()
		tx := blobTransaction(0, 100000, big.NewInt(1000), big.NewInt(100), big.NewInt(100), key, 1, nil)
		block := createTestBlock(big.NewInt(1000), big.NewInt(time.Now().Unix()), types.Transactions{tx})

		pool.saveAndPruneBlobStorage(block)
		time.Sleep(10 * time.Millisecond)

		saved, err := pool.GetBlobSidecarFromStorage(block.Number(), 0)
		require.NoError(t, err)
		require.NotNil(t, saved)
	})
}

// sumPendingQueued recomputes pendingCount/queuedCount from the source-of-truth
// per-sender lists. It runs under pool.mu RLock to keep the snapshot consistent.
func sumPendingQueued(pool *TxPool) (uint64, uint64) {
	pool.mu.RLock()
	defer pool.mu.RUnlock()
	pool.txMu.RLock()
	defer pool.txMu.RUnlock()
	var p, q uint64
	for _, list := range pool.pending {
		p += uint64(list.Len())
	}
	for _, list := range pool.queue {
		q += uint64(list.Len())
	}
	return p, q
}

func assertCountsMatch(t *testing.T, pool *TxPool, label string) {
	t.Helper()
	wantP, wantQ := sumPendingQueued(pool)
	pool.mu.RLock()
	gotP, gotQ := pool.pendingCount, pool.queuedCount
	pool.mu.RUnlock()
	if gotP != wantP {
		t.Fatalf("%s: pendingCount drift: counter=%d actual=%d", label, gotP, wantP)
	}
	if gotQ != wantQ {
		t.Fatalf("%s: queuedCount drift: counter=%d actual=%d", label, gotQ, wantQ)
	}
}

// largeCapTxPool wires a TxPool with high slot caps so multi-sender benchmarks
// don't trip the global limit before the workload begins.
func largeCapTxPool(execAll, nonExecAll uint64) *TxPool {
	cfg := testTxPoolConfig
	cfg.ExecSlotsAll = execAll
	cfg.NonExecSlotsAll = nonExecAll
	cfg.ExecSlotsAccount = 64
	cfg.NonExecSlotsAccount = 64

	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	chain := &testBlockChain{
		statedb:       statedb,
		gasLimit:      1_000_000_000,
		chainHeadFeed: new(event.Feed),
		txMap:         make(map[common.Hash]*types.Transaction),
	}
	return NewTxPool(cfg, params.TestChainConfig, chain, &dummyGovModule{chainConfig: params.TestChainConfig})
}

// TestTxPoolPendingQueuedCountInvariant exercises the full mutation surface of
// pool.pending / pool.queue and checks the running counters track the actual
// per-sender list sums after every operation. Covers: queue inserts, pending
// promotion via reset, replacement, eviction by balance drop, gap-induced
// demotion, removeTx, cap-overflow (per-account + global), GasPrice reset,
// and Clear.
func TestTxPoolPendingQueuedCountInvariant(t *testing.T) {
	t.Parallel()

	cfg := testTxPoolConfig
	cfg.ExecSlotsAll = 256
	cfg.NonExecSlotsAll = 64
	cfg.ExecSlotsAccount = 8
	cfg.NonExecSlotsAccount = 8

	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	chain := &testBlockChain{
		statedb:       statedb,
		gasLimit:      1_000_000_000,
		chainHeadFeed: new(event.Feed),
		txMap:         make(map[common.Hash]*types.Transaction),
	}
	pool := NewTxPool(cfg, params.TestChainConfig, chain, &dummyGovModule{chainConfig: params.TestChainConfig})
	defer pool.Stop()
	assertCountsMatch(t, pool, "init")

	const numKeys = 80
	keys := make([]*ecdsa.PrivateKey, numKeys)
	accs := make([]common.Address, numKeys)
	for i := range keys {
		keys[i], _ = crypto.GenerateKey()
		accs[i] = crypto.PubkeyToAddress(keys[i].PublicKey)
		testAddBalance(pool, accs[i], new(big.Int).Mul(big.NewInt(1_000_000_000), big.NewInt(1_000_000)))
	}

	rng := rand.New(rand.NewSource(0xC0FFEE))

	// Phase 1: contiguous-nonce inserts from many senders — they should all flow
	// straight into pending after the addTx promotion pass.
	for i, key := range keys {
		for n := 0; n < 3; n++ {
			tx := transaction(uint64(n), 21000, key)
			if err := pool.AddRemote(tx); err != nil {
				t.Fatalf("phase1 sender %d nonce %d: %v", i, n, err)
			}
		}
	}
	assertCountsMatch(t, pool, "phase1 contiguous adds")

	// Phase 2: gapped-nonce inserts that should land in queue.
	for i, key := range keys[:numKeys/2] {
		tx := transaction(uint64(10+rng.Intn(4)), 21000, key)
		if err := pool.AddRemote(tx); err != nil {
			t.Fatalf("phase2 sender %d: %v", i, err)
		}
	}
	assertCountsMatch(t, pool, "phase2 gapped adds")

	// Phase 3: replacements (same nonce, higher price for the eth-replace path).
	for i, key := range keys[:10] {
		tx := pricedTransaction(0, 21000, big.NewInt(2), key)
		// Replacement may return ErrAlreadyNonceExistInPool if priceBump not met;
		// pre-Magma config requires strictly higher gasPrice, which 2>1 satisfies.
		_ = pool.AddRemote(tx)
		_ = i
	}
	assertCountsMatch(t, pool, "phase3 replacements")

	// Phase 4: state-nonce bump triggers demoteUnexecutables on next reset, which
	// strips low-nonce pending txs and may push trailing ones back to queue.
	for _, addr := range accs[:numKeys/4] {
		testSetNonce(pool, addr, 2)
	}
	pool.lockedReset(nil, nil)
	assertCountsMatch(t, pool, "phase4 nonce bump + reset")

	// Phase 5: balance crash on some senders — Filter() drops in promote/demote.
	for _, addr := range accs[numKeys/4 : numKeys/2] {
		pool.mu.Lock()
		pool.currentState.SetBalance(addr, big.NewInt(0))
		pool.mu.Unlock()
	}
	pool.lockedReset(nil, nil)
	assertCountsMatch(t, pool, "phase5 balance crash + reset")

	// Phase 6: direct removeTx for some still-alive hashes — exercises both the
	// pending strict-Remove (with invalidated trailing txs) and the queue branch.
	pool.mu.Lock()
	victims := []common.Hash{}
	for _, addr := range accs {
		if list := pool.pending[addr]; list != nil {
			for _, tx := range list.Flatten() {
				if rng.Intn(4) == 0 {
					victims = append(victims, tx.Hash())
				}
			}
		}
		if list := pool.queue[addr]; list != nil {
			for _, tx := range list.Flatten() {
				if rng.Intn(3) == 0 {
					victims = append(victims, tx.Hash())
				}
			}
		}
	}
	for _, h := range victims {
		pool.removeTx(h, true)
	}
	pool.mu.Unlock()
	assertCountsMatch(t, pool, "phase6 removeTx")

	// Phase 7: per-account cap-overflow — load >ExecSlotsAccount contiguous txs
	// from one fresh sender. The per-account cap fires inside promoteExecutables
	// for the queue side via list.Cap(NonExecSlotsAccount).
	bulkKey, _ := crypto.GenerateKey()
	bulkAddr := crypto.PubkeyToAddress(bulkKey.PublicKey)
	testAddBalance(pool, bulkAddr, new(big.Int).Mul(big.NewInt(1_000_000_000), big.NewInt(1_000_000)))
	for n := 0; n < int(cfg.NonExecSlotsAccount)+20; n++ {
		// Use a nonce gap so they pile into the queue, not pending.
		_ = pool.AddRemote(transaction(uint64(100+n), 21000, bulkKey))
	}
	assertCountsMatch(t, pool, "phase7 per-account cap")

	// Phase 8: global cap-overflow — keep pumping fresh senders until
	// ExecSlotsAll trips and the spammer-equalize path runs.
	for i := 0; i < 200; i++ {
		k, _ := crypto.GenerateKey()
		a := crypto.PubkeyToAddress(k.PublicKey)
		testAddBalance(pool, a, new(big.Int).Mul(big.NewInt(1_000_000_000), big.NewInt(1_000_000)))
		for n := 0; n < 4; n++ {
			_ = pool.AddRemote(transaction(uint64(n), 21000, k))
		}
	}
	assertCountsMatch(t, pool, "phase8 global cap")

	// Phase 9: SetGasPrice on a non-Magma chain wipes the pool entirely.
	pool.SetGasPrice(big.NewInt(1000000))
	assertCountsMatch(t, pool, "phase9 SetGasPrice")

	// Phase 10: Clear() must zero both counters.
	for n := 0; n < 5; n++ {
		_ = pool.AddRemote(pricedTransaction(uint64(n), 21000, big.NewInt(1000000), keys[0]))
	}
	pool.Clear()
	assertCountsMatch(t, pool, "phase10 Clear")
}

// BenchmarkAddTxManySenders measures addTx cost when the pool already holds
// txs from many senders. With the O(N_senders) sum gone from promoteExecutables,
// per-op time should be roughly flat across N. Without the fix it scales linearly.
func BenchmarkAddTxManySenders1k(b *testing.B)   { benchmarkAddTxManySenders(b, 1_000) }
func BenchmarkAddTxManySenders10k(b *testing.B)  { benchmarkAddTxManySenders(b, 10_000) }
func BenchmarkAddTxManySenders100k(b *testing.B) { benchmarkAddTxManySenders(b, 100_000) }

func benchmarkAddTxManySenders(b *testing.B, numSenders int) {
	pool := largeCapTxPool(uint64(numSenders*4), uint64(numSenders*4))
	defer pool.Stop()

	// Preload pool.pending with one tx from each of numSenders different senders.
	// Use promoteTx + currentState fiddling directly to keep preload time bounded;
	// going through AddRemote would also pay O(N_senders) per preload step.
	pool.mu.Lock()
	for i := 0; i < numSenders; i++ {
		key, _ := crypto.GenerateKey()
		addr := crypto.PubkeyToAddress(key.PublicKey)
		pool.currentState.AddBalance(addr, new(big.Int).Mul(big.NewInt(1_000_000_000), big.NewInt(1_000_000)))
		tx := transaction(0, 21000, key)
		pool.all.Add(tx)
		pool.priced.Put(tx)
		pool.promoteTx(addr, tx.Hash(), tx)
	}
	pool.mu.Unlock()

	// Dedicated sender we'll spam addTx from; nonce advances each iteration.
	senderKey, _ := crypto.GenerateKey()
	senderAddr := crypto.PubkeyToAddress(senderKey.PublicKey)
	testAddBalance(pool, senderAddr, new(big.Int).Mul(big.NewInt(1_000_000_000), big.NewInt(1_000_000)))

	txs := make([]*types.Transaction, b.N)
	for i := range txs {
		txs[i] = transaction(uint64(i), 21000, senderKey)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := pool.AddRemote(txs[i]); err != nil {
			b.Fatalf("AddRemote %d: %v", i, err)
		}
	}
	b.StopTimer()

	// Post-bench correctness sanity check on the counters.
	wantP, wantQ := sumPendingQueued(pool)
	pool.mu.RLock()
	gotP, gotQ := pool.pendingCount, pool.queuedCount
	pool.mu.RUnlock()
	if gotP != wantP || gotQ != wantQ {
		b.Fatalf("counter drift after bench: pending counter=%d actual=%d, queued counter=%d actual=%d",
			gotP, wantP, gotQ, wantQ)
	}
}

// TestChainPreCommitReset verifies the pool resets to a new head on
// ChainPreCommitEvent alone, using the event-supplied state — before any
// ChainHeadEvent for the block arrives and before StateAt could serve it.
func TestChainPreCommitReset(t *testing.T) {
	t.Parallel()

	pool, key := setupTxPool()
	defer pool.Stop()

	from, _ := deriveSender(transaction(0, 100000, key))
	if err := pool.AddRemote(transaction(0, 100000, key)); err != nil {
		t.Fatalf("add tx: %v", err)
	}
	if pending, _ := pool.Stats(); pending != 1 {
		t.Fatalf("pending = %d, want 1", pending)
	}

	// Mine the tx in a private state copy only; the chain's StateAt still
	// returns nonce 0, so a successful demotion proves the event state is used.
	bc := pool.chain.(*testBlockChain)
	minedState := bc.statedb.Copy()
	minedState.SetNonce(from, 1)
	parent := bc.CurrentBlock()

	// Events that must be skipped: a block not extending the pool head, and a
	// child block without state. If either advanced the pool head, the valid
	// event below would fail its parent-linkage check and never apply.
	orphan := types.NewBlock(&types.Header{Number: big.NewInt(5), ParentHash: common.HexToHash("0xdead")}, nil, nil)
	bc.chainPreCommitFeed.Send(ChainPreCommitEvent{Block: orphan, State: minedState})
	stateless := types.NewBlock(&types.Header{Number: big.NewInt(3), ParentHash: parent.Hash()}, nil, nil)
	bc.chainPreCommitFeed.Send(ChainPreCommitEvent{Block: stateless})

	block := types.NewBlock(&types.Header{Number: big.NewInt(1), ParentHash: parent.Hash()}, nil, nil)
	bc.chainPreCommitFeed.Send(ChainPreCommitEvent{Block: block, State: minedState})

	waitPoolHead(t, pool, 1)
	if pending, queued := pool.Stats(); pending != 0 || queued != 0 {
		t.Fatalf("pool not drained after the early reset: pending=%d queued=%d", pending, queued)
	}
}

// poolHeight returns the number of the block whose state the pool is on.
func poolHeight(pool *TxPool) uint64 {
	pool.mu.RLock()
	defer pool.mu.RUnlock()
	return pool.currentBlockNumber
}

// waitPoolHead waits until the pool has reset to the given block number.
func waitPoolHead(t *testing.T, pool *TxPool, number uint64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for poolHeight(pool) != number {
		if time.Now().After(deadline) {
			t.Fatalf("pool head is %d, want %d", poolHeight(pool), number)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestLoopStartsAtPoolHead: the chain head moves after NewTxPool has reset the pool
// and before the event loop runs. The loop must start at the block of the pool, or it
// ignores the early reset to the next one.
func TestLoopStartsAtPoolHead(t *testing.T) {
	t.Parallel()

	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	bc := &testBlockChain{statedb: statedb, gasLimit: 10000000, chainHeadFeed: new(event.Feed)}
	genesis := bc.CurrentBlock()
	block := types.NewBlock(&types.Header{Number: big.NewInt(1), ParentHash: genesis.Hash()}, nil, nil)
	bc.onSubscribeHead = func() { bc.head.Store(block) }

	pool := NewTxPool(testTxPoolConfig, params.TestChainConfig, bc, &dummyGovModule{chainConfig: params.TestChainConfig})
	defer pool.Stop()
	if got := poolHeight(pool); got != 0 {
		t.Fatalf("pool head is %d after NewTxPool, want 0", got)
	}

	bc.chainPreCommitFeed.Send(ChainPreCommitEvent{Block: block, State: statedb.Copy()})
	waitPoolHead(t, pool, 1)
}

// waitHeadEventsHandled returns when the event loop has handled every head
// event sent so far. The loop takes head events in order and ignores one
// without a block, so once that one has left the channel the loop has finished
// with every event before it.
func waitHeadEventsHandled(t *testing.T, pool *TxPool) {
	t.Helper()
	pool.chain.(*testBlockChain).chainHeadFeed.Send(ChainHeadEvent{})
	waitEventsTaken(t, func() int { return len(pool.chainHeadCh) })
}

// waitPreCommitEventsHandled is waitHeadEventsHandled for pre-commit events.
func waitPreCommitEventsHandled(t *testing.T, pool *TxPool) {
	t.Helper()
	pool.chain.(*testBlockChain).chainPreCommitFeed.Send(ChainPreCommitEvent{})
	waitEventsTaken(t, func() int { return len(pool.chainPreCommitCh) })
}

func waitEventsTaken(t *testing.T, queued func() int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for queued() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the event loop left %d events in its channel", queued())
		}
		time.Sleep(time.Millisecond)
	}
}

// rewindUnderPool moves the pool to block 1, removes that block from the chain
// (a rewind) and stores blocks 1' and 2' with one head event for the tip (a
// batch import). The reset of that event cannot walk from block 1: it gives up
// without reading the head state and leaves the pool on height 1.
func rewindUnderPool(t *testing.T, pool *TxPool) (bc *testBlockChain, tip *types.Block) {
	t.Helper()
	bc = pool.chain.(*testBlockChain)
	parent := bc.CurrentBlock()
	bc.blocks = new(sync.Map)
	bc.blocks.Store(parent.Hash(), parent)
	old := types.NewBlock(&types.Header{Number: big.NewInt(1), ParentHash: parent.Hash()}, nil, nil)
	bc.blocks.Store(old.Hash(), old)
	bc.head.Store(old)
	bc.chainHeadFeed.Send(ChainHeadEvent{Block: old})
	waitPoolHead(t, pool, 1)

	bc.blocks.Delete(old.Hash())
	sibling := types.NewBlock(&types.Header{Number: big.NewInt(1), ParentHash: parent.Hash(), Extra: []byte{7}}, nil, nil)
	tip = types.NewBlock(&types.Header{Number: big.NewInt(2), ParentHash: sibling.Hash()}, nil, nil)
	bc.blocks.Store(sibling.Hash(), sibling)
	bc.blocks.Store(tip.Hash(), tip)
	bc.head.Store(tip)
	reads := bc.stateReads.Load()
	bc.chainHeadFeed.Send(ChainHeadEvent{Block: tip})
	waitHeadEventsHandled(t, pool)
	if got := poolHeight(pool); got != 1 {
		t.Fatalf("pool head is %d after the tip's head event, want 1: the reset is expected to give up", got)
	}
	if got := bc.stateReads.Load(); got != reads {
		t.Fatalf("the reset that gave up read the head state %d times, want 0", got-reads)
	}
	return bc, tip
}

// TestRepeatedHeadEventAfterUnwalkableReset: a reset that cannot walk from the
// old head gives up and leaves the pool as it is, and the loop moves on to the
// new head. A second head event for that same block is then not a duplicate:
// it resets the pool, and this time the walk starts from a block the chain has.
func TestRepeatedHeadEventAfterUnwalkableReset(t *testing.T) {
	t.Parallel()

	pool, _ := setupTxPool()
	defer pool.Stop()
	bc, tip := rewindUnderPool(t, pool)

	bc.chainHeadFeed.Send(ChainHeadEvent{Block: tip})
	waitPoolHead(t, pool, 2)
}

// TestChainPreCommitResetAfterFailedHeadReset covers the order in which the
// ChainHeadEvent of a block is handled before its ChainPreCommitEvent, and the
// state of the block cannot be read at that moment. The failed reset must not
// count as done: the pre-commit event that arrives afterwards still has to apply.
func TestChainPreCommitResetAfterFailedHeadReset(t *testing.T) {
	t.Parallel()

	pool, key := setupTxPool()
	defer pool.Stop()

	from, _ := deriveSender(transaction(0, 100000, key))
	if err := pool.AddRemote(transaction(0, 100000, key)); err != nil {
		t.Fatalf("add tx: %v", err)
	}

	bc := pool.chain.(*testBlockChain)
	minedState := bc.statedb.Copy()
	minedState.SetNonce(from, 1)
	parent := bc.CurrentBlock()

	bc.failedStateRoot = common.HexToHash("0x123")
	bc.stateReadFailed = make(chan struct{}, 1)
	block := types.NewBlock(&types.Header{Number: big.NewInt(1), ParentHash: parent.Hash(), Root: bc.failedStateRoot}, nil, nil)
	bc.head.Store(block)

	bc.chainHeadFeed.Send(ChainHeadEvent{Block: block})
	select {
	case <-bc.stateReadFailed:
	case <-time.After(5 * time.Second):
		t.Fatal("pool did not attempt the head reset")
	}
	if got := poolHeight(pool); got != 0 {
		t.Fatalf("pool head is %d after a failed reset, want 0", got)
	}

	bc.chainPreCommitFeed.Send(ChainPreCommitEvent{Block: block, State: minedState})
	waitPoolHead(t, pool, 1)
	if pending, queued := pool.Stats(); pending != 0 || queued != 0 {
		t.Fatalf("pool not drained by the early reset: pending=%d queued=%d", pending, queued)
	}
}

// TestResetGivesUpWhenOldBranchCannotBeWalked: when the pool cannot walk from
// its old head to the new one, reset gives up and leaves the pool as it is.
// The pool keeps the old state, height and content until a later head event
// that it can walk from. This also decides whether a blob transaction the
// pool holds survives such an event (see the sidecar tests).
func TestResetGivesUpWhenOldBranchCannotBeWalked(t *testing.T) {
	pool, key := setupTxPool()
	defer pool.Stop()
	if err := pool.AddRemote(transaction(0, 100000, key)); err != nil {
		t.Fatalf("add tx: %v", err)
	}
	bc, tip := rewindUnderPool(t, pool)

	// The next head event starts from the tip, which the chain has.
	next := types.NewBlock(&types.Header{Number: big.NewInt(3), ParentHash: tip.Hash()}, nil, nil)
	bc.blocks.Store(next.Hash(), next)
	bc.head.Store(next)
	bc.chainHeadFeed.Send(ChainHeadEvent{Block: next})
	waitPoolHead(t, pool, 3)
	if pending, _ := pool.Stats(); pending != 1 {
		t.Fatalf("pending = %d, want 1", pending)
	}
}

// preCommitFixture is a pool with one pending transaction, and a block that
// includes it together with the state after it. The chain of the fixture
// stores only the blocks a test adds, like a chain whose block write failed.
type preCommitFixture struct {
	pool   *TxPool
	bc     *testBlockChain
	tx     *types.Transaction
	parent *types.Block
	block  *types.Block   // child of parent that includes tx; not stored
	mined  *state.StateDB // state after block
}

func newPreCommitFixture(t *testing.T) *preCommitFixture {
	t.Helper()
	pool, key := setupTxPool()
	t.Cleanup(pool.Stop)

	f := &preCommitFixture{pool: pool, bc: pool.chain.(*testBlockChain), tx: transaction(0, 100000, key)}
	sender, err := deriveSender(f.tx)
	require.NoError(t, err)
	if err := pool.AddRemote(f.tx); err != nil {
		t.Fatalf("add tx: %v", err)
	}
	f.parent = f.bc.CurrentBlock()
	f.bc.blocks = new(sync.Map)
	f.bc.blocks.Store(f.parent.Hash(), f.parent)
	f.block = types.NewBlock(&types.Header{Number: big.NewInt(1), ParentHash: f.parent.Hash()}, []*types.Transaction{f.tx}, nil)
	f.mined = f.bc.statedb.Copy()
	f.mined.SetNonce(sender, 1)
	return f
}

// announce sends the pre-commit event of the fixture block and waits until
// the pool has reset to it, which removes the transaction from the pool.
func (f *preCommitFixture) announce(t *testing.T) {
	t.Helper()
	f.bc.chainPreCommitFeed.Send(ChainPreCommitEvent{Block: f.block, State: f.mined.Copy()})
	waitPoolHead(t, f.pool, 1)
	if pending, queued := f.pool.Stats(); pending != 0 || queued != 0 {
		t.Fatalf("pool not drained by the early reset: pending=%d queued=%d", pending, queued)
	}
}

// waitTxInPool waits until the transaction of the fixture is in the pool.
func (f *preCommitFixture) waitTxInPool(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for f.pool.Get(f.tx.Hash()) == nil {
		if time.Now().After(deadline) {
			t.Fatal("the transaction of the unwritten block did not return to the pool")
		}
		time.Sleep(time.Millisecond)
	}
}

// keptBlock returns the block the pool keeps from its last early reset.
func (f *preCommitFixture) keptBlock() *types.Block {
	f.pool.mu.RLock()
	defer f.pool.mu.RUnlock()
	return f.pool.preCommitHead
}

// TestChainPreCommitUnwrittenBlock: the pool has reset early to a block, and
// that block is then not written. Nothing tells the pool. The next
// head event is for another block; the pool must move onto it and offer the
// transactions of the unwritten block again, unless the new chain has them.
func TestChainPreCommitUnwrittenBlock(t *testing.T) {
	t.Run("a sibling becomes the head", func(t *testing.T) {
		t.Parallel()
		f := newPreCommitFixture(t)
		f.announce(t)
		require.NotNil(t, f.keptBlock())

		sibling := types.NewBlock(&types.Header{Number: big.NewInt(1), ParentHash: f.parent.Hash(), Extra: []byte{1}}, nil, nil)
		f.bc.blocks.Store(sibling.Hash(), sibling)
		f.bc.head.Store(sibling)
		f.bc.chainHeadFeed.Send(ChainHeadEvent{Block: sibling})
		f.waitTxInPool(t)
		require.Equal(t, uint64(1), poolHeight(f.pool))
		require.Nil(t, f.keptBlock(), "the kept block is dropped when the pool leaves it")
	})
	t.Run("a sibling with the same transaction becomes the head", func(t *testing.T) {
		t.Parallel()
		f := newPreCommitFixture(t)
		f.announce(t)

		f.bc.stateByRoot = new(sync.Map)
		root := common.HexToHash("0x51b")
		f.bc.stateByRoot.Store(root, f.mined)
		sibling := types.NewBlock(&types.Header{Number: big.NewInt(1), ParentHash: f.parent.Hash(), Root: root, Extra: []byte{1}}, []*types.Transaction{f.tx}, nil)
		f.bc.blocks.Store(sibling.Hash(), sibling)
		f.bc.head.Store(sibling)
		f.bc.chainHeadFeed.Send(ChainHeadEvent{Block: sibling})

		// The pre-commit event of a child of the sibling applies only once the pool
		// is on the sibling.
		child := types.NewBlock(&types.Header{Number: big.NewInt(2), ParentHash: sibling.Hash()}, nil, nil)
		deadline := time.Now().Add(5 * time.Second)
		for poolHeight(f.pool) != 2 {
			if time.Now().After(deadline) {
				t.Fatal("the pool did not reset to the child of the sibling")
			}
			f.bc.chainPreCommitFeed.Send(ChainPreCommitEvent{Block: child, State: f.mined.Copy()})
			time.Sleep(time.Millisecond)
		}
		require.Nil(t, f.pool.Get(f.tx.Hash()), "the transaction is in the new chain and must not return")
	})
	t.Run("the head event of a descendant of a sibling comes first", func(t *testing.T) {
		t.Parallel()
		f := newPreCommitFixture(t)
		f.announce(t)

		sibling := types.NewBlock(&types.Header{Number: big.NewInt(1), ParentHash: f.parent.Hash(), Extra: []byte{1}}, nil, nil)
		child := types.NewBlock(&types.Header{Number: big.NewInt(2), ParentHash: sibling.Hash()}, nil, nil)
		f.bc.blocks.Store(sibling.Hash(), sibling)
		f.bc.blocks.Store(child.Hash(), child)
		f.bc.head.Store(child)
		f.bc.chainHeadFeed.Send(ChainHeadEvent{Block: child})
		waitPoolHead(t, f.pool, 2)
		f.waitTxInPool(t)
	})
	t.Run("the chain is rewound before the head event arrives", func(t *testing.T) {
		t.Parallel()
		f := newPreCommitFixture(t)
		f.block = types.NewBlock(&types.Header{Number: big.NewInt(1), ParentHash: f.parent.Hash(), Root: common.HexToHash("0xa")}, []*types.Transaction{f.tx}, nil)
		f.announce(t)
		f.bc.chainHeadFeed.Send(ChainHeadEvent{Block: f.block})
		waitHeadEventsHandled(t, f.pool)
		require.NotNil(t, f.keptBlock(), "the chain does not have the block any more")
		require.Equal(t, f.parent.Hash(), f.pool.Head().Hash())

		sibling := types.NewBlock(&types.Header{Number: big.NewInt(1), ParentHash: f.parent.Hash(), Extra: []byte{1}}, nil, nil)
		f.bc.blocks.Store(sibling.Hash(), sibling)
		f.bc.head.Store(sibling)
		f.bc.chainHeadFeed.Send(ChainHeadEvent{Block: sibling})
		f.waitTxInPool(t)
		require.Equal(t, sibling.Hash(), f.pool.Head().Hash())
	})
	t.Run("the old branch cannot be walked", func(t *testing.T) {
		// Rewind, then a batch import: the parent of the unwritten block is
		// gone as well. The pool keeps its content until a head event that it
		// can walk from.
		t.Parallel()
		f := newPreCommitFixture(t)
		f.announce(t)

		f.bc.blocks.Delete(f.parent.Hash())
		tip := types.NewBlock(&types.Header{Number: big.NewInt(3), ParentHash: common.HexToHash("0xdead")}, nil, nil)
		f.bc.blocks.Store(tip.Hash(), tip)
		f.bc.head.Store(tip)
		f.bc.chainHeadFeed.Send(ChainHeadEvent{Block: tip})
		waitHeadEventsHandled(t, f.pool)
		require.Equal(t, uint64(1), poolHeight(f.pool))

		next := types.NewBlock(&types.Header{Number: big.NewInt(4), ParentHash: tip.Hash()}, nil, nil)
		f.bc.blocks.Store(next.Hash(), next)
		f.bc.head.Store(next)
		f.bc.chainHeadFeed.Send(ChainHeadEvent{Block: next})
		waitPoolHead(t, f.pool, 4)
		require.Nil(t, f.keptBlock())
		require.NotNil(t, f.pool.Get(f.tx.Hash()))
	})
	// A failed write can leave the body of the block in the database.
	for _, stored := range []bool{false, true} {
		t.Run(fmt.Sprintf("the next head is too far away to walk to, body stored=%v", stored), func(t *testing.T) {
			t.Parallel()
			f := newPreCommitFixture(t)
			f.announce(t)
			if stored {
				f.bc.blocks.Store(f.block.Hash(), f.block)
			}

			tip := types.NewBlock(&types.Header{Number: big.NewInt(100), ParentHash: common.HexToHash("0xdead")}, nil, nil)
			f.bc.blocks.Store(tip.Hash(), tip)
			f.bc.head.Store(tip)
			f.bc.chainHeadFeed.Send(ChainHeadEvent{Block: tip})
			waitPoolHead(t, f.pool, 100)
			require.NotNil(t, f.pool.Get(f.tx.Hash()))
		})
	}
}

// TestChainPreCommitConfirmed: the head event of the block of the early reset does
// not reset the pool again, and the pool stops keeping the block.
func TestChainPreCommitConfirmed(t *testing.T) {
	t.Parallel()
	f := newPreCommitFixture(t)
	f.announce(t)
	require.NotNil(t, f.keptBlock())
	reads := f.bc.stateReads.Load()

	f.bc.blocks.Store(f.block.Hash(), f.block)
	f.bc.head.Store(f.block)
	f.bc.chainHeadFeed.Send(ChainHeadEvent{Block: f.block})
	deadline := time.Now().Add(5 * time.Second)
	for f.keptBlock() != nil {
		if time.Now().After(deadline) {
			t.Fatal("the pool still keeps the block after its head event")
		}
		time.Sleep(time.Millisecond)
	}
	require.Equal(t, reads, f.bc.stateReads.Load())
	require.Equal(t, uint64(1), poolHeight(f.pool))
	require.Equal(t, f.block.Hash(), f.pool.Head().Hash())
	require.Nil(t, f.pool.Get(f.tx.Hash()))
}

// blobGuardFixture is a pool with blob storage and one funded sender. Blocks
// carry blob transactions without sidecars, as blocks received from the
// network do. Each block has its own state root and state, which the chain of
// the fixture returns for that root.
type blobGuardFixture struct {
	pool    *TxPool
	bc      *testBlockChain
	key     *ecdsa.PrivateKey
	from    common.Address
	parent  *types.Block
	roots   int64
	missing <-chan *MissingBlobSidecar
}

func newBlobGuardFixture(t *testing.T) *blobGuardFixture {
	t.Helper()
	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	bc := &testBlockChain{statedb: statedb, gasLimit: 1000000, chainHeadFeed: new(event.Feed), txMap: make(map[common.Hash]*types.Transaction)}
	cfg := params.TestKaiaConfig("osaka")
	cfg.Governance.KIP71.LowerBoundBaseFee = 1
	cfg.Governance.KIP71.UpperBoundBaseFee = 1
	poolCfg := testTxPoolConfig
	blobCfg := DefaultBlobStorageConfig(t.TempDir())
	poolCfg.BlobStorageConfig = &blobCfg
	pool := NewTxPool(poolCfg, cfg, bc, &dummyGovModule{chainConfig: cfg})
	t.Cleanup(pool.Stop)

	key, _ := crypto.GenerateKey()
	f := &blobGuardFixture{
		pool: pool, bc: bc, key: key, from: crypto.PubkeyToAddress(key.PublicKey),
		parent: bc.CurrentBlock(), missing: pool.SubscribeMissingBlobSidecars(),
	}
	testAddBalance(pool, f.from, big.NewInt(params.KAIA))
	bc.blocks = new(sync.Map)
	bc.blocks.Store(f.parent.Hash(), f.parent)
	bc.stateByRoot = new(sync.Map)
	return f
}

// blobTx returns a blob transaction of the sender with its sidecar.
func (f *blobGuardFixture) blobTx(nonce uint64) *types.Transaction {
	return blobTransaction(nonce, 100000, big.NewInt(1000), big.NewInt(100), f.pool.blobBaseFee, f.key, 1, nil)
}

// block returns a child of parent that contains the transactions (blob
// transactions without their sidecars) and leaves the sender at the nonce.
func (f *blobGuardFixture) block(parent *types.Block, nonce uint64, txs ...*types.Transaction) (*types.Block, *state.StateDB) {
	f.roots++
	root := common.BigToHash(big.NewInt(0x1000 + f.roots))
	statedb := f.bc.statedb.Copy()
	statedb.SetNonce(f.from, nonce)
	f.bc.stateByRoot.Store(root, statedb)
	body := make([]*types.Transaction, len(txs))
	for i, tx := range txs {
		body[i] = tx
		if tx.Type() == types.TxTypeEthereumBlob {
			body[i] = tx.WithoutBlobTxSidecar()
		}
	}
	header := &types.Header{Number: new(big.Int).Add(parent.Number(), common.Big1), ParentHash: parent.Hash(), Time: big.NewInt(time.Now().Unix()), Root: root, Extra: []byte{byte(f.roots)}}
	return types.NewBlock(header, body, nil), statedb
}

// preCommit sends the pre-commit event of the block.
func (f *blobGuardFixture) preCommit(block *types.Block, statedb *state.StateDB) {
	f.bc.chainPreCommitFeed.Send(ChainPreCommitEvent{Block: block, State: statedb.Copy()})
}

// head makes the block the chain head and sends its head event.
func (f *blobGuardFixture) head(block *types.Block) {
	f.bc.blocks.Store(block.Hash(), block)
	f.bc.head.Store(block)
	f.bc.chainHeadFeed.Send(ChainHeadEvent{Block: block})
}

// requireSaved waits until the sidecar of the transaction is in the blob
// storage for the block, and checks that it was not reported as missing.
func (f *blobGuardFixture) requireSaved(t *testing.T, block *types.Block, tx *types.Transaction) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case m := <-f.missing:
			t.Fatalf("sidecar of block %v reported missing although the pool had it", m.BlockNum)
		default:
		}
		got, err := f.pool.GetBlobSidecarFromStorage(block.Number(), 0)
		if err == nil && got != nil {
			require.Equal(t, tx.BlobTxSidecar().Commitments, got.Commitments)
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("sidecar of block %d was not saved: %v", block.NumberU64(), err)
		}
		time.Sleep(time.Millisecond)
	}
}

// requireInPool checks that the blob transaction is in the pool with its sidecar.
func (f *blobGuardFixture) requireInPool(t *testing.T, tx *types.Transaction) {
	t.Helper()
	sidecar, err := f.pool.GetBlobSidecarFromPool(tx.Hash())
	require.NoError(t, err)
	require.NotNil(t, sidecar)
}

// requireNotTaken waits until the pool has handled the events sent so far and
// checks that it is still on the given height with the blob transaction in it.
func (f *blobGuardFixture) requireNotTaken(t *testing.T, height uint64, tx *types.Transaction) {
	t.Helper()
	waitPreCommitEventsHandled(t, f.pool)
	waitHeadEventsHandled(t, f.pool)
	require.Equal(t, height, poolHeight(f.pool), "there must be no early reset while a blob sidecar is at stake")
	f.requireInPool(t, tx)
}

// TestPreCommitResetGuardsBlobSidecars: a node stores the blob sidecars of a
// new head from its own pool, in the head event of the block, before the pool
// is reset. An early reset removes transactions from the pool first, so the
// pool does not take it while a blob transaction is in the new block or
// anywhere in the pool.
func TestPreCommitResetGuardsBlobSidecars(t *testing.T) {
	t.Run("blob block: pre-commit event, then head event", func(t *testing.T) {
		f := newBlobGuardFixture(t)
		tx := f.blobTx(0)
		require.NoError(t, f.pool.AddRemote(tx))
		block, statedb := f.block(f.parent, 1, tx)
		f.preCommit(block, statedb)
		f.requireNotTaken(t, 0, tx)
		f.head(block)
		f.requireSaved(t, block, tx)
		waitPoolHead(t, f.pool, 1)
		_, err := f.pool.GetBlobSidecarFromPool(tx.Hash())
		require.Error(t, err, "the head event resets the pool after it stored the sidecar")
	})
	t.Run("blob block that the pool has no transaction of", func(t *testing.T) {
		// The decision does not depend on the pool holding the transaction.
		f := newBlobGuardFixture(t)
		block, statedb := f.block(f.parent, 1, f.blobTx(0))
		f.preCommit(block, statedb)
		waitPreCommitEventsHandled(t, f.pool)
		require.Equal(t, uint64(0), poolHeight(f.pool))
		f.head(block)
		waitPoolHead(t, f.pool, 1)
	})
	t.Run("two blob blocks, both pre-commit events before the first head event", func(t *testing.T) {
		f := newBlobGuardFixture(t)
		tx0, tx1 := f.blobTx(0), f.blobTx(1)
		require.NoError(t, f.pool.AddRemote(tx0))
		require.NoError(t, f.pool.AddRemote(tx1))
		block0, state0 := f.block(f.parent, 1, tx0)
		block1, state1 := f.block(block0, 2, tx1)
		f.preCommit(block0, state0)
		f.preCommit(block1, state1)
		f.requireNotTaken(t, 0, tx1)
		f.head(block0)
		f.requireSaved(t, block0, tx0)
		f.head(block1)
		f.requireSaved(t, block1, tx1)
		waitPoolHead(t, f.pool, 2)
	})
	t.Run("plain block while the pool holds a blob transaction", func(t *testing.T) {
		f := newBlobGuardFixture(t)
		tx := f.blobTx(0)
		require.NoError(t, f.pool.AddRemote(tx))
		plain, statedb := f.block(f.parent, 0)
		f.preCommit(plain, statedb)
		f.requireNotTaken(t, 0, tx)
		f.head(plain)
		waitPoolHead(t, f.pool, 1)
		f.requireInPool(t, tx)
	})
	t.Run("plain block while the pool holds a queued blob transaction", func(t *testing.T) {
		f := newBlobGuardFixture(t)
		tx := f.blobTx(3) // nonce gap: queued, not pending
		require.NoError(t, f.pool.AddRemote(tx))
		pending, queued := f.pool.Stats()
		require.Equal(t, []int{0, 1}, []int{pending, queued})
		plain, statedb := f.block(f.parent, 0)
		f.preCommit(plain, statedb)
		f.requireNotTaken(t, 0, tx)
	})
	t.Run("plain block and no blob transaction in the pool: early reset", func(t *testing.T) {
		// The pool reaches the block before any head event.
		f := newBlobGuardFixture(t)
		plain, statedb := f.block(f.parent, 0)
		f.preCommit(plain, statedb)
		waitPoolHead(t, f.pool, 1)
	})
	t.Run("plain candidate with a competing transaction, blob sibling becomes the head", func(t *testing.T) {
		// The pool holds a blob transaction. A plain candidate includes
		// another transaction of the same sender and nonce. Its early reset
		// would move the nonce forward and evict the blob transaction with
		// its sidecar. The candidate is never written; the block that
		// becomes the head includes the blob transaction.
		for _, order := range []string{"pre-commit event first", "head event first"} {
			t.Run(order, func(t *testing.T) {
				f := newBlobGuardFixture(t)
				tx := f.blobTx(0)
				require.NoError(t, f.pool.AddRemote(tx))
				competing := pricedTransaction(0, 100000, big.NewInt(1000), f.key)
				candidate, candidateState := f.block(f.parent, 1, competing)
				canonical, _ := f.block(f.parent, 1, tx)

				if order == "pre-commit event first" {
					f.preCommit(candidate, candidateState)
					f.requireNotTaken(t, 0, tx)
					f.head(canonical)
				} else {
					f.head(canonical)
					f.preCommit(candidate, candidateState)
				}
				f.requireSaved(t, canonical, tx)
				waitPoolHead(t, f.pool, 1)
			})
		}
	})
	t.Run("blob transaction admitted after an early reset onto a block that is not written", func(t *testing.T) {
		// The pool is on the state of an unwritten plain block when the blob
		// transaction arrives. The head event of the block that is written
		// instead stores the sidecar if that block includes the transaction,
		// and leaves the transaction in the pool otherwise.
		for _, included := range []bool{true, false} {
			t.Run(fmt.Sprintf("sibling includes it=%v", included), func(t *testing.T) {
				f := newBlobGuardFixture(t)
				unwritten, statedb := f.block(f.parent, 0)
				f.preCommit(unwritten, statedb)
				waitPoolHead(t, f.pool, 1)

				tx := f.blobTx(0)
				require.NoError(t, f.pool.AddRemote(tx))
				if included {
					sibling, _ := f.block(f.parent, 1, tx)
					f.head(sibling)
					f.requireSaved(t, sibling, tx)
					return
				}
				sibling, _ := f.block(f.parent, 0)
				f.head(sibling)
				// A plain child of the sibling shows that the pool is on the
				// sibling; with the blob transaction in the pool its pre-commit event
				// does not apply, its head event does.
				child, _ := f.block(sibling, 0)
				f.head(child)
				waitPoolHead(t, f.pool, 2)
				f.requireInPool(t, tx)
				require.Empty(t, f.missing)
			})
		}
	})
}

// TestRewindThenDelayedHeadStoresSidecar: the pool holds a blob transaction.
// The chain is rewound and two replacement blocks are written; the first
// includes the blob transaction. The head event of the second block is
// handled before the head event of the first. The pool cannot walk from its
// old head, which the rewind removed, so the reset for the second block gives
// up and leaves the pool as it is (TestResetGivesUpWhenOldBranchCannotBeWalked).
// The transaction is therefore still in the pool when the delayed head event
// of the first block looks for it, and its sidecar is stored.
func TestRewindThenDelayedHeadStoresSidecar(t *testing.T) {
	f := newBlobGuardFixture(t)
	tx := f.blobTx(0)
	require.NoError(t, f.pool.AddRemote(tx))

	// A plain block becomes the head; the blob transaction prevents an early reset.
	old, oldState := f.block(f.parent, 0)
	f.preCommit(old, oldState)
	f.requireNotTaken(t, 0, tx)
	f.head(old)
	waitPoolHead(t, f.pool, 1)
	f.requireInPool(t, tx)

	// Rewind, then two replacement blocks.
	f.bc.blocks.Delete(old.Hash())
	first, firstState := f.block(f.parent, 1, tx)
	second, _ := f.block(first, 1)
	f.preCommit(first, firstState)
	f.bc.blocks.Store(first.Hash(), first)
	f.head(second)
	f.requireNotTaken(t, 1, tx)

	f.bc.chainHeadFeed.Send(ChainHeadEvent{Block: first})
	f.requireSaved(t, first, tx)
}

// raisedPriceGovModule raises the base fee from the given block on.
type raisedPriceGovModule struct {
	dummyGovModule
	from atomic.Uint64
}

func (m *raisedPriceGovModule) GetParamSet(blockNum uint64) gov.ParamSet {
	pset := m.dummyGovModule.GetParamSet(blockNum)
	if from := m.from.Load(); from != 0 && blockNum >= from {
		pset.LowerBoundBaseFee, pset.UpperBoundBaseFee = 50, 50
	}
	return pset
}

// The parameters of the next block are read from the state of a block. An early
// reset must leave them, and the head that the pool reports, to the head event.
func TestPreCommitResetLeavesPriceToHeadEvent(t *testing.T) {
	f := newBlobGuardFixture(t)
	module := &raisedPriceGovModule{dummyGovModule: *f.pool.govModule.(*dummyGovModule)}
	f.pool.mu.Lock()
	f.pool.govModule = module
	f.pool.mu.Unlock()
	head := func(price int64, block *types.Block) func() bool {
		return func() bool {
			return f.pool.GasPrice().Int64() == price && f.pool.Head().Hash() == block.Hash()
		}
	}

	first, firstState := f.block(f.parent, 0)
	f.preCommit(first, firstState)
	waitPoolHead(t, f.pool, 1)
	require.True(t, head(2, f.parent)())

	// The next block needs the price of the first one, so there is no early reset
	// to it before the head event of the first one.
	second, secondState := f.block(first, 1)
	f.preCommit(second, secondState)
	waitPreCommitEventsHandled(t, f.pool)
	require.Equal(t, uint64(1), poolHeight(f.pool))

	module.from.Store(2)
	reads := f.bc.stateReads.Load()
	f.head(first)
	require.Eventually(t, head(50, first), 5*time.Second, time.Millisecond)
	require.Equal(t, reads, f.bc.stateReads.Load(), "the head event must not read the state again")
	f.head(second)
	require.Eventually(t, head(50, second), 5*time.Second, time.Millisecond)
	require.Equal(t, uint64(2), poolHeight(f.pool))
}

// recordingTxPoolModule recognizes the transactions of one sender.
type recordingTxPoolModule struct {
	from      common.Address
	preResets atomic.Int64
	resets    atomic.Int64
	oldHeads  [2]atomic.Pointer[types.Header] // of the last PreReset and PostReset
}

func (m *recordingTxPoolModule) PreAddTx(*types.Transaction, bool) error { return nil }

func (m *recordingTxPoolModule) IsModuleTx(tx *types.Transaction) bool {
	from, _ := deriveSender(tx)
	return from == m.from
}
func (m *recordingTxPoolModule) GetCheckBalance() func(*types.Transaction) error { return nil }

func (m *recordingTxPoolModule) IsReady(map[uint64]*types.Transaction, uint64, types.Transactions) bool {
	return true
}

func (m *recordingTxPoolModule) PreReset(oldHead, _ *types.Header) []common.Hash {
	m.oldHeads[0].Store(oldHead)
	m.preResets.Add(1)
	return nil
}

func (m *recordingTxPoolModule) PostReset(oldHead, _ *types.Header, _, _ map[common.Address]types.Transactions) {
	m.oldHeads[1].Store(oldHead)
	m.resets.Add(1)
}

// A module checks its transactions against the chain, which does not have the
// block at an early reset.
func TestPreCommitResetWaitsForModuleTx(t *testing.T) {
	f := newBlobGuardFixture(t)
	module := &recordingTxPoolModule{from: f.from}
	f.pool.RegisterTxPoolModule(module)

	// No module transaction in the pool: the module hears of the block once it is the head.
	first, firstState := f.block(f.parent, 0)
	f.preCommit(first, firstState)
	waitPoolHead(t, f.pool, 1)
	require.Zero(t, module.preResets.Load()+module.resets.Load())

	// One arrives before the head event, which then resets the pool in full.
	require.NoError(t, f.pool.AddRemote(pricedTransaction(0, 100000, big.NewInt(1000), f.key)))
	reads := f.bc.stateReads.Load()
	f.head(first)
	require.Eventually(t, func() bool { return module.resets.Load() == 1 }, 5*time.Second, time.Millisecond)
	require.Equal(t, reads+1, f.bc.stateReads.Load())
	for i := range module.oldHeads {
		require.Equal(t, f.parent.Hash(), module.oldHeads[i].Load().Hash(), "both hooks get the same heads")
	}

	second, secondState := f.block(first, 1)
	f.preCommit(second, secondState)
	waitPreCommitEventsHandled(t, f.pool)
	require.Equal(t, uint64(1), poolHeight(f.pool))
	f.head(second)
	waitPoolHead(t, f.pool, 2)
	require.Eventually(t, func() bool { return module.resets.Load() == 2 }, 5*time.Second, time.Millisecond)
	require.Zero(t, f.pool.all.Count())

	// Without one, the head event only runs the two module hooks.
	third, thirdState := f.block(second, 1)
	f.preCommit(third, thirdState)
	waitPoolHead(t, f.pool, 3)
	require.Equal(t, int64(2), module.preResets.Load())
	reads = f.bc.stateReads.Load()
	f.head(third)
	require.Eventually(t, func() bool { return module.resets.Load() == 3 }, 5*time.Second, time.Millisecond)
	require.Equal(t, int64(3), module.preResets.Load())
	require.Equal(t, reads, f.bc.stateReads.Load())
}

// A node that does not build blocks resets its pool only at the head event.
func TestPreCommitResetOnlyIfConfigured(t *testing.T) {
	statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	bc := &testBlockChain{statedb: statedb, gasLimit: 10000000, chainHeadFeed: new(event.Feed)}
	config := testTxPoolConfig
	config.PreCommitReset = false
	pool := NewTxPool(config, params.TestChainConfig, bc, &dummyGovModule{chainConfig: params.TestChainConfig})
	defer pool.Stop()

	block := types.NewBlock(&types.Header{Number: big.NewInt(1), ParentHash: bc.CurrentBlock().Hash()}, nil, nil)
	require.Zero(t, bc.chainPreCommitFeed.Send(ChainPreCommitEvent{Block: block, State: statedb.Copy()}))
	bc.head.Store(block)
	bc.chainHeadFeed.Send(ChainHeadEvent{Block: block})
	waitPoolHead(t, pool, 1)
	require.Equal(t, block.Hash(), pool.Head().Hash())
}

// A transaction that the pool has already takes the sender and the fee payer from there.
func TestAddTxReusesKnownSender(t *testing.T) {
	queued := captureSenderRecovery(t)
	pool, key := setupTxPool()
	defer pool.Stop()
	payer, _ := crypto.GenerateKey()
	testAddBalance(pool, crypto.PubkeyToAddress(payer.PublicKey), big.NewInt(params.KAIA))
	tx := feeDelegatedTx(0, 40000, big.NewInt(1), big.NewInt(0), key, payer)
	require.NoError(t, pool.AddRemote(tx))

	signer := &senderCountingSigner{Signer: pool.signer}
	pool.signer = signer
	again := func(tx *types.Transaction) *types.Transaction {
		data, err := rlp.EncodeToBytes(tx)
		require.NoError(t, err)
		decoded := new(types.Transaction)
		require.NoError(t, rlp.DecodeBytes(data, decoded))
		return decoded
	}
	known := again(tx)
	require.ErrorContains(t, pool.AddRemote(known), "known transaction")
	require.ErrorContains(t, pool.AddRemotes([]*types.Transaction{again(tx)})[0], "known transaction")
	require.Empty(t, queued())
	_, err := types.SenderPubkey(signer, known)
	require.NoError(t, err)
	_, err = types.SenderFeePayerPubkey(signer, known)
	require.NoError(t, err)
	require.Zero(t, signer.recovered.Load())
	require.NoError(t, pool.AddRemote(again(transaction(1, 100000, key))))
	require.NotZero(t, signer.recovered.Load())
}
