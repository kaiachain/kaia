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

package statedb

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/storage/database"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	childHash     = common.HexToHash("1341655") // 20190805 in hexadecimal
	parentHash    = common.HexToHash("1343A3F") // 20199999 in hexadecimal
	childExtHash  = childHash.ExtendZero()
	parentExtHash = parentHash.ExtendZero()
)

func TestDatabase_Reference(t *testing.T) {
	memDB := database.NewMemoryDBManager()
	db := NewDatabaseWithNewCache(memDB, &TrieNodeCacheConfig{CacheType: CacheTypeLocal, LocalCacheSizeMiB: 128})

	assert.Equal(t, memDB, db.DiskDB())
	assert.Equal(t, 1, len(db.nodes)) // {} : {}

	db.Reference(childExtHash, parentExtHash)
	assert.Equal(t, 1, len(db.nodes)) // {} : {}

	child := &cachedNode{}
	parent := &cachedNode{}
	db.nodes[childExtHash] = child
	db.nodes[parentExtHash] = parent

	// Call Reference after updating db.nodes
	db.Reference(childExtHash, parentExtHash)
	assert.Equal(t, 3, len(db.nodes))
	assert.Equal(t, uint64(1), child.parents)
	assert.Equal(t, uint64(1), parent.children[childExtHash])

	// Just calling Reference does not have effect
	db.Reference(childExtHash, parentExtHash)
	assert.Equal(t, 3, len(db.nodes))
	assert.Equal(t, uint64(1), child.parents)
	assert.Equal(t, uint64(1), parent.children[childExtHash])
}

func TestDatabase_DeReference(t *testing.T) {
	memDB := database.NewMemoryDBManager()
	db := NewDatabaseWithNewCache(memDB, &TrieNodeCacheConfig{CacheType: CacheTypeLocal, LocalCacheSizeMiB: 128})
	assert.Equal(t, 1, len(db.nodes)) // {} : {}

	db.Dereference(parentHash)
	assert.Equal(t, 1, len(db.nodes)) // {} : {}
	assert.Equal(t, uint64(0), db.gcnodes)
	assert.Equal(t, common.StorageSize(0), db.gcsize)

	child := &cachedNode{}
	parent := &cachedNode{}
	db.nodes[childExtHash] = child
	db.nodes[parentExtHash] = parent

	db.Reference(childExtHash, parentExtHash)
	assert.Equal(t, 3, len(db.nodes))
	assert.Equal(t, uint64(1), child.parents)
	assert.Equal(t, uint64(1), parent.children[childExtHash])
	assert.Equal(t, uint64(0), db.gcnodes)
	assert.Equal(t, common.StorageSize(0), db.gcsize)

	db.Dereference(parentHash)
	assert.Equal(t, 1, len(db.nodes))
	assert.Equal(t, uint64(0), child.parents)
	assert.Equal(t, uint64(0), parent.children[childExtHash])
	assert.Equal(t, uint64(2), db.gcnodes)
	assert.Equal(t, common.StorageSize(64), db.gcsize)
}

func TestDatabase_Size(t *testing.T) {
	memDB := database.NewMemoryDBManager()
	db := NewDatabaseWithNewCache(memDB, &TrieNodeCacheConfig{CacheType: CacheTypeLocal, LocalCacheSizeMiB: 128})

	totalMemorySize, _, preimagesSize := db.Size()
	assert.Equal(t, common.StorageSize(0), totalMemorySize)
	assert.Equal(t, common.StorageSize(0), preimagesSize)

	child := &cachedNode{}
	parent := &cachedNode{}
	db.nodes[childExtHash] = child
	db.nodes[parentExtHash] = parent

	db.Reference(childExtHash, parentExtHash)

	totalMemorySize, _, preimagesSize = db.Size()
	assert.Equal(t, common.StorageSize(128), totalMemorySize)
	assert.Equal(t, common.StorageSize(0), preimagesSize)

	db.preimagesSize += 100
	totalMemorySize, _, preimagesSize = db.Size()
	assert.Equal(t, common.StorageSize(128), totalMemorySize)
	assert.Equal(t, common.StorageSize(100), preimagesSize)
}

func TestCache(t *testing.T) {
	memDB := database.NewMemoryDBManager()
	db := NewDatabaseWithNewCache(memDB, &TrieNodeCacheConfig{CacheType: CacheTypeLocal, LocalCacheSizeMiB: 10})

	for range 100 {
		key, value := common.MakeRandomBytes(256), common.MakeRandomBytes(63*1024) // fastcache can store entrie under 64KB
		db.trieNodeCache.Set(key, value)
		rValue, found := db.trieNodeCache.Has(key)

		assert.Equal(t, true, found)
		assert.Equal(t, value, rValue)
	}
}

// commitTestState commits the state of block number to memory and hands it over to db.
func commitTestState(t *testing.T, db *Database, parent common.Hash, number uint64, must bool) (common.Hash, bool) {
	db.RLockGCCachedNode()
	defer db.RUnlockGCCachedNode()

	var opts *TrieOpts
	if db.LivePruning() {
		opts = &TrieOpts{PruningBlockNumber: number}
	}
	tr, err := NewTrie(parent, db, opts)
	require.NoError(t, err)
	require.NoError(t, tr.TryUpdate([]byte("key"), bytes.Repeat([]byte{byte(number)}, 40)))
	root, err := tr.Commit(nil)
	require.NoError(t, err)
	written, err := db.CommitState(root, number, must)
	require.NoError(t, err)
	return root, written
}

// TestDatabase_CommitState tests which states are written to disk, which stay
// in memory and which are written when the database stops.
func TestDatabase_CommitState(t *testing.T) {
	const numBlocks = 10
	tcs := map[string]struct {
		cfg       RetentionConfig
		must      uint64          // the block whose state must be written
		written   map[uint64]bool // the states written by CommitState
		atStop    []uint64        // the states written by Stop
		oldestMem uint64          // the oldest state in memory before Stop
	}{
		"full": {
			cfg:       RetentionConfig{CacheSize: 512, BlockInterval: 6, TriesInMemory: 3},
			must:      4,
			written:   map[uint64]bool{4: true, 6: true},
			atStop:    []uint64{9, 10},
			oldestMem: 8,
		},
		"archive": {
			cfg:       RetentionConfig{ArchiveMode: true, CacheSize: 512, BlockInterval: 4, TriesInMemory: 3},
			written:   map[uint64]bool{1: true, 2: true, 3: true, 4: true, 5: true, 6: true, 7: true, 8: true, 9: true, 10: true},
			oldestMem: numBlocks + 1,
		},
	}
	for name, tc := range tcs {
		t.Run(name, func(t *testing.T) {
			db := NewDatabase(database.NewMemoryDBManager())
			db.Start(tc.cfg)

			roots := make([]common.Hash, numBlocks+1)
			for num := uint64(1); num <= numBlocks; num++ {
				root, written := commitTestState(t, db, roots[num-1], num, num == tc.must)
				assert.Equal(t, tc.written[num], written, num)
				roots[num] = root
			}

			onDisk := func(num uint64) bool { return db.DoesExistNodeInPersistent(roots[num].ExtendZero()) }
			inMemory := func(num uint64) bool {
				db.lock.RLock()
				defer db.lock.RUnlock()
				_, ok := db.nodes[roots[num].ExtendZero()]
				return ok
			}
			// A state written to disk leaves the memory at once.
			assert.Eventually(t, func() bool {
				for num := uint64(1); num <= numBlocks; num++ {
					if inMemory(num) != (num >= tc.oldestMem && !tc.written[num]) {
						return false
					}
				}
				return true
			}, 5*time.Second, 5*time.Millisecond, "the states in memory")
			for num := uint64(1); num <= numBlocks; num++ {
				assert.Equal(t, tc.written[num], onDisk(num), num)
			}

			db.Stop(numBlocks, roots[10], common.Hash{}, roots[9])
			for num := uint64(1); num <= numBlocks; num++ {
				assert.Equal(t, tc.written[num] || slices.Contains(tc.atStop, num), onDisk(num), num)
			}
			size, _, _ := db.Size()
			assert.Zero(t, size)
		})
	}
}

// TestDatabase_CommitState_CacheSize tests that the nodes in memory are written
// to disk once they exceed CacheSize, even if the state is not.
func TestDatabase_CommitState_CacheSize(t *testing.T) {
	db := NewDatabase(database.NewMemoryDBManager())
	db.Start(RetentionConfig{CacheSize: 0, BlockInterval: 128, TriesInMemory: 128})
	defer db.Stop(1)

	root, written := commitTestState(t, db, common.Hash{}, 1, false)
	assert.False(t, written)
	assert.True(t, db.DoesExistNodeInPersistent(root.ExtendZero()))
	assert.Empty(t, db.Nodes())
}

// TestDatabase_CommitState_LivePruning tests that the nodes a state made
// obsolete are deleted from disk after the retention.
func TestDatabase_CommitState_LivePruning(t *testing.T) {
	dbm := database.NewMemoryDBManager()
	dbm.WritePruningEnabled()
	db := NewDatabase(dbm)
	assert.False(t, db.LivePruning())
	db.Start(RetentionConfig{CacheSize: 512, BlockInterval: 1, TriesInMemory: 128, LivePruningRetention: 3})
	assert.True(t, db.LivePruning())

	roots := make([]common.Hash, 11)
	for num := uint64(1); num <= 10; num++ {
		roots[num], _ = commitTestState(t, db, roots[num-1], num, false)
	}
	assert.Eventually(t, func() bool {
		last, err := dbm.ReadLastPrunedBlockNumber()
		return err == nil && last == 7
	}, 5*time.Second, 5*time.Millisecond)
	assert.Empty(t, dbm.ReadPruningMarks(1, 8))
	assert.NotEmpty(t, dbm.ReadPruningMarks(8, 0))
	db.Stop(10, roots[10])

	// The state of a block is made obsolete by the next block.
	for num := uint64(1); num <= 10; num++ {
		assert.Equal(t, num >= 7, db.DoesExistNodeInPersistent(roots[num].ExtendZero()), num)
	}
}

// TestDatabase_CommitState_NotStarted tests that a database that does not keep
// the states of a chain refuses them.
func TestDatabase_CommitState_NotStarted(t *testing.T) {
	_, err := NewDatabase(database.NewMemoryDBManager()).CommitState(common.HexToHash("0x1"), 1, true)
	assert.ErrorIs(t, err, errNotStarted)
}
