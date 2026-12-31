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

package downloader

import (
	"testing"

	"github.com/kaiachain/kaia/storage/database"
	"github.com/stretchr/testify/assert"
)

func TestFastTrieProgress(t *testing.T) {
	table := database.NewMemoryDBManager().Table(database.FastTrieProgress)
	assert.Equal(t, uint64(0), readFastTrieProgress(table))

	writeFastTrieProgress(table, 20190815)
	assert.Equal(t, uint64(20190815), readFastTrieProgress(table))

	writeFastTrieProgress(table, 20199999)
	assert.Equal(t, uint64(20199999), readFastTrieProgress(table))
}
