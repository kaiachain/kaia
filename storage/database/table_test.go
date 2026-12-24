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

package database

import (
	"testing"

	"github.com/kaiachain/kaia/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTables(t *testing.T) {
	dbm := NewMemoryDBManager()
	db := dbm.Table(ChildChainTxHashes)
	k := testHash(1)

	_, err := db.Get(k)
	assert.ErrorIs(t, err, dataNotFoundErr)

	require.NoError(t, db.Put(k, []byte{7}))
	v, err := db.Get(k)
	require.NoError(t, err)
	assert.Equal(t, []byte{7}, v)

	// stored under prefix || key, in the directory of the table
	raw, err := dbm.(*databaseManager).getDatabase(bridgeServiceDB).Get(append([]byte("ccTxHash"), k...))
	require.NoError(t, err)
	assert.Equal(t, []byte{7}, raw)

	require.NoError(t, db.Delete(k))
	ok, err := db.Has(k)
	require.NoError(t, err)
	assert.False(t, ok)
}

// TestTableStoredKeys pins the directory and the prefix of every table. A change
// here makes the data of existing nodes unreadable.
func TestTableStoredKeys(t *testing.T) {
	expected := [tableIDSize]struct{ dir, prefix string }{
		databaseDirs:       {"misc", "databaseDirectory"},
		migrationOldDBPath: {"misc", "migrationOldDBPath"},

		ChaindatafetcherCheckpoint: {"misc", "chaindatafetcherCheckpoint"},

		FastTrieProgress: {"misc", "TrieSync"},

		BloomBits: {"misc", "B"},

		ChildChainTxHashes:      {"bridgeservice", "ccTxHash"},
		LastIndexedBlock:        {"bridgeservice", "LastIndexedBlockKey"},
		AnchoredBlock:           {"bridgeservice", "LastServiceChainTxReceipt"},
		ReceiptsFromParentChain: {"bridgeservice", "receiptFromParentChain"},
		HandleTxHashes:          {"bridgeservice", "vt-tx-hash-key-"},
		ParentOperatorFeePayer:  {"bridgeservice", "parentOperatorFeePayer"},
		ChildOperatorFeePayer:   {"bridgeservice", "childOperatorFeePayer"},
	}
	for id, table := range tables {
		require.NotEmpty(t, expected[id].prefix, "table %d is not pinned", id)
		assert.Equal(t, expected[id].dir, dbBaseDirs[table.dir], "directory of %q", table.name)
		assert.Equal(t, expected[id].prefix, table.prefix, "prefix of %q", table.name)
	}
}

func TestTablesOfAllDatabases(t *testing.T) {
	for _, dbm := range dbManagers {
		for _, id := range []TableID{ChildChainTxHashes, BloomBits} {
			require.NoError(t, dbm.Table(id).Put(testHash(1), []byte{1}))
			v, err := dbm.Table(id).Get(testHash(1))
			require.NoError(t, err)
			assert.Equal(t, []byte{1}, v)
		}
	}
}

func TestTableBatch(t *testing.T) {
	dbm := NewMemoryDBManager()
	db := dbm.Table(ChildChainTxHashes)

	batch := db.NewBatch()
	require.NoError(t, batch.Put(testHash(1), []byte{1}))
	require.NoError(t, batch.Put(testHash(2), []byte{2}))
	require.NoError(t, batch.Delete(testHash(2)))
	_, err := db.Get(testHash(1))
	assert.ErrorIs(t, err, dataNotFoundErr, "not written before Write")
	require.NoError(t, batch.Write())

	v, err := db.Get(testHash(1))
	require.NoError(t, err)
	assert.Equal(t, []byte{1}, v)
	_, err = db.Get(testHash(2))
	assert.ErrorIs(t, err, dataNotFoundErr)
}

// testHash is a hash ending with b.
func testHash(b byte) []byte {
	return common.BytesToHash([]byte{b}).Bytes()
}
