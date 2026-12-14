// Modifications Copyright 2024 The Kaia Authors
// Copyright 2019 The klaytn Authors
// This file is part of the klaytn library.
//
// The klaytn library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The klaytn library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the klaytn library. If not, see <http://www.gnu.org/licenses/>.
// Modified and improved for the Kaia development.

package sc

import (
	"math/big"
	"os"
	"testing"

	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/storage/database"
	"github.com/stretchr/testify/assert"
)

const testDirPat = "kaia-test-child-chain-data-"

func TestChildChainData_ReadAndWrite_ChildChainTxHash(t *testing.T) {
	dir, err := os.MkdirTemp("", testDirPat)
	if err != nil {
		t.Fatalf("cannot create temporary directory: %v", err)
	}
	defer os.RemoveAll(dir)

	dbc := &database.DBConfig{Dir: dir, DBType: database.LevelDB, LevelDBCacheSize: 32, PebbleDBCacheSize: 32, OpenFilesLimit: 32}
	dbm := database.NewDBManager(dbc)
	defer dbm.Close()

	ccBlockHash := common.HexToHash("0x0e0e0e0e0e0e0e0e0e0e0e0e0e0e0e0e")
	ccTxHash := common.HexToHash("0x0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f")

	// Before writing the data into DB, nil should be returned.
	ccTxHashFromDB := readHash(dbm.Table(database.ChildChainTxHashes), ccBlockHash.Bytes())
	assert.Equal(t, common.Hash{}, ccTxHashFromDB)

	// After writing the data into DB, data should be returned.
	writeHash(dbm.Table(database.ChildChainTxHashes), ccBlockHash.Bytes(), ccTxHash)
	ccTxHashFromDB = readHash(dbm.Table(database.ChildChainTxHashes), ccBlockHash.Bytes())
	assert.NotNil(t, ccTxHashFromDB)
	assert.Equal(t, ccTxHash, ccTxHashFromDB)

	ccBlockHashFake := common.HexToHash("0x0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a")
	// Invalid information should not return the data.
	ccTxHashFromDB = readHash(dbm.Table(database.ChildChainTxHashes), ccBlockHashFake.Bytes())
	assert.Equal(t, common.Hash{}, ccTxHashFromDB)
}

func TestChildChainData_ReadAndWrite_LastIndexedBlockNumber(t *testing.T) {
	dir, err := os.MkdirTemp("", testDirPat)
	if err != nil {
		t.Fatalf("cannot create temporary directory: %v", err)
	}
	defer os.RemoveAll(dir)

	dbc := &database.DBConfig{Dir: dir, DBType: database.LevelDB, LevelDBCacheSize: 32, PebbleDBCacheSize: 32, OpenFilesLimit: 32}
	dbm := database.NewDBManager(dbc)
	defer dbm.Close()

	blockNum := uint64(123)

	blockNumFromDB := readNumber(dbm.Table(database.LastIndexedBlock))
	assert.Equal(t, uint64(0), blockNumFromDB)

	writeNumber(dbm.Table(database.LastIndexedBlock), blockNum)
	blockNumFromDB = readNumber(dbm.Table(database.LastIndexedBlock))
	assert.Equal(t, blockNum, blockNumFromDB)

	newBlockNum := uint64(321)
	writeNumber(dbm.Table(database.LastIndexedBlock), newBlockNum)
	blockNumFromDB = readNumber(dbm.Table(database.LastIndexedBlock))
	assert.Equal(t, newBlockNum, blockNumFromDB)
}

func TestChildChainData_ReadAndWrite_ReceiptFromParentChain(t *testing.T) {
	dir, err := os.MkdirTemp("", testDirPat)
	if err != nil {
		t.Fatalf("cannot create temporary directory: %v", err)
	}
	defer os.RemoveAll(dir)

	dbc := &database.DBConfig{Dir: dir, DBType: database.LevelDB, LevelDBCacheSize: 32, PebbleDBCacheSize: 32, OpenFilesLimit: 32}
	dbm := database.NewDBManager(dbc)
	defer dbm.Close()

	blockHash := common.HexToHash("0x0e0e0e0e0e0e0e0e0e0e0e0e0e0e0e0e")
	rct := &types.Receipt{}
	rct.TxHash = common.BigToHash(big.NewInt(12345))
	rct.GasUsed = uint64(12345)
	rct.Status = types.ReceiptStatusSuccessful

	rctFromDB := readReceiptFromParentChain(dbm.Table(database.ReceiptsFromParentChain), blockHash)
	assert.Nil(t, rctFromDB)

	writeReceiptFromParentChain(dbm.Table(database.ReceiptsFromParentChain), blockHash, rct)
	rctFromDB = readReceiptFromParentChain(dbm.Table(database.ReceiptsFromParentChain), blockHash)

	assert.Equal(t, rct.Status, rctFromDB.Status)
	assert.Equal(t, rct.GasUsed, rctFromDB.GasUsed)
	assert.Equal(t, rct.TxHash, rctFromDB.TxHash)

	newBlockHash := common.HexToHash("0x0f0f0e0e0e0e0e0e0e0e0e0e0e0e0f0f")
	rctFromDB = readReceiptFromParentChain(dbm.Table(database.ReceiptsFromParentChain), newBlockHash)
	assert.Nil(t, rctFromDB)
}

func TestChildChainData_ReadAndWrite_ValueTransferTxHash(t *testing.T) {
	dir, err := os.MkdirTemp("", testDirPat)
	if err != nil {
		t.Fatalf("cannot create temporary directory: %v", err)
	}
	defer os.RemoveAll(dir)

	dbc := &database.DBConfig{Dir: dir, DBType: database.LevelDB, LevelDBCacheSize: 32, PebbleDBCacheSize: 32, OpenFilesLimit: 32}
	dbm := database.NewDBManager(dbc)
	defer dbm.Close()

	rTxHash := common.HexToHash("0x0e0e0e0e0e0e0e0e0e0e0e0e0e0e0e0e")
	hTxHash := common.HexToHash("0x0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f")

	// Before writing the data into DB, nil should be returned.
	hTxHashFromDB := readHash(dbm.Table(database.HandleTxHashes), rTxHash.Bytes())
	assert.Equal(t, common.Hash{}, hTxHashFromDB)

	// After writing the data into DB, data should be returned.
	writeHash(dbm.Table(database.HandleTxHashes), rTxHash.Bytes(), hTxHash)
	hTxHashFromDB = readHash(dbm.Table(database.HandleTxHashes), rTxHash.Bytes())
	assert.NotNil(t, hTxHashFromDB)
	assert.Equal(t, hTxHash, hTxHashFromDB)

	ccBlockHashFake := common.HexToHash("0x0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a")
	// Invalid information should not return the data.
	hTxHashFromDB = readHash(dbm.Table(database.HandleTxHashes), ccBlockHashFake.Bytes())
	assert.Equal(t, common.Hash{}, hTxHashFromDB)
}

func TestChildChainData_ReadAndWrite_AnchoredBlockNumber(t *testing.T) {
	dir, err := os.MkdirTemp("", testDirPat)
	if err != nil {
		t.Fatalf("cannot create temporary directory: %v", err)
	}
	defer os.RemoveAll(dir)

	dbc := &database.DBConfig{Dir: dir, DBType: database.LevelDB, LevelDBCacheSize: 32, PebbleDBCacheSize: 32, OpenFilesLimit: 32}
	dbm := database.NewDBManager(dbc)
	defer dbm.Close()

	blockNum := uint64(123)

	blockNumFromDB := readNumber(dbm.Table(database.AnchoredBlock))
	assert.Equal(t, uint64(0), blockNumFromDB)

	writeNumber(dbm.Table(database.AnchoredBlock), blockNum)
	blockNumFromDB = readNumber(dbm.Table(database.AnchoredBlock))
	assert.Equal(t, blockNum, blockNumFromDB)

	newBlockNum := uint64(321)
	writeNumber(dbm.Table(database.AnchoredBlock), newBlockNum)
	blockNumFromDB = readNumber(dbm.Table(database.AnchoredBlock))
	assert.Equal(t, newBlockNum, blockNumFromDB)
}

func TestChildChainData_ReadAndWrite_OperatorFeePayer(t *testing.T) {
	dir, err := os.MkdirTemp("", testDirPat)
	if err != nil {
		t.Fatalf("cannot create temporary directory: %v", err)
	}
	defer os.RemoveAll(dir)

	firstAddr := common.HexToAddress("0x1")
	secondAddr := common.HexToAddress("0x2")

	dbc := &database.DBConfig{Dir: dir, DBType: database.LevelDB, LevelDBCacheSize: 32, PebbleDBCacheSize: 32, OpenFilesLimit: 32}
	dbm := database.NewDBManager(dbc)
	defer dbm.Close()

	// check initial value
	{
		feePayer := readAddress(dbm.Table(database.ParentOperatorFeePayer))
		assert.Equal(t, common.Address{}, feePayer)
	}
	{
		feePayer := readAddress(dbm.Table(database.ChildOperatorFeePayer))
		assert.Equal(t, common.Address{}, feePayer)
	}

	// check write/read
	{
		writeAddress(dbm.Table(database.ParentOperatorFeePayer), firstAddr)
		feePayer := readAddress(dbm.Table(database.ParentOperatorFeePayer))
		assert.Equal(t, firstAddr, feePayer)
	}
	{
		writeAddress(dbm.Table(database.ChildOperatorFeePayer), secondAddr)
		feePayer := readAddress(dbm.Table(database.ChildOperatorFeePayer))
		assert.Equal(t, secondAddr, feePayer)
	}

	// check write zero address and read
	{
		writeAddress(dbm.Table(database.ParentOperatorFeePayer), common.Address{})
		feePayer := readAddress(dbm.Table(database.ParentOperatorFeePayer))
		assert.Equal(t, common.Address{}, feePayer)
	}
	{
		writeAddress(dbm.Table(database.ChildOperatorFeePayer), common.Address{})
		feePayer := readAddress(dbm.Table(database.ChildOperatorFeePayer))
		assert.Equal(t, common.Address{}, feePayer)
	}
}
