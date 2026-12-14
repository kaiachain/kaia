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

package downloader

import (
	"math/big"

	"github.com/kaiachain/kaia/storage/database"
)

// readFastTrieProgress retrieves the number of tries nodes fast synced to allow
// reporting correct numbers across restarts.
func readFastTrieProgress(t *database.Table) uint64 {
	data, _ := t.Get(nil)
	if len(data) == 0 {
		return 0
	}
	return new(big.Int).SetBytes(data).Uint64()
}

// writeFastTrieProgress stores the fast sync trie process counter to support
// retrieving it across restarts.
func writeFastTrieProgress(t *database.Table, count uint64) {
	if err := t.Put(nil, new(big.Int).SetUint64(count).Bytes()); err != nil {
		logger.Crit("Failed to store fast sync trie progress", "err", err)
	}
}
