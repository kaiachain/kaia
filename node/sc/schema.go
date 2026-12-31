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

package sc

import (
	"bytes"
	"encoding/binary"

	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/rlp"
	"github.com/kaiachain/kaia/storage/database"
)

// writeHash and readHash keep a hash under key in table t.
func writeHash(t *database.Table, key []byte, hash common.Hash) {
	if err := t.Put(key, hash.Bytes()); err != nil {
		logger.Crit("Failed to store a hash", "table", t, "err", err)
	}
}

func readHash(t *database.Table, key []byte) common.Hash {
	data, _ := t.Get(key)
	return common.BytesToHash(data)
}

// writeNumber and readNumber keep the block number of table t.
func writeNumber(t *database.Table, number uint64) {
	if err := t.Put(nil, common.Int64ToByteBigEndian(number)); err != nil {
		logger.Crit("Failed to store a block number", "table", t, "number", number, "err", err)
	}
}

func readNumber(t *database.Table) uint64 {
	data, _ := t.Get(nil)
	if len(data) != 8 {
		return 0
	}
	return binary.BigEndian.Uint64(data)
}

// writeAddress and readAddress keep the address of table t.
func writeAddress(t *database.Table, addr common.Address) {
	if err := t.Put(nil, addr.Bytes()); err != nil {
		logger.Crit("Failed to store an address", "table", t, "address", addr.String(), "err", err)
	}
}

func readAddress(t *database.Table) common.Address {
	data, _ := t.Get(nil)
	return common.BytesToAddress(data)
}

// writeReceiptFromParentChain writes a receipt received from parent chain to child chain
// with corresponding block hash. It assumes that a child chain has only one parent chain.
func writeReceiptFromParentChain(t *database.Table, blockHash common.Hash, receipt *types.Receipt) {
	receiptForStorage := (*types.ReceiptForStorage)(receipt)
	byte, err := rlp.EncodeToBytes(receiptForStorage)
	if err != nil {
		logger.Crit("Failed to RLP encode receipt received from parent chain", "receipt.TxHash", receipt.TxHash, "err", err)
	}
	if err = t.Put(blockHash.Bytes(), byte); err != nil {
		logger.Crit("Failed to store receipt received from parent chain", "receipt.TxHash", receipt.TxHash, "err", err)
	}
}

// readReceiptFromParentChain returns a receipt received from parent chain to child chain
// with corresponding block hash. It assumes that a child chain has only one parent chain.
func readReceiptFromParentChain(t *database.Table, blockHash common.Hash) *types.Receipt {
	data, _ := t.Get(blockHash.Bytes())
	if len(data) == 0 {
		return nil
	}
	serviceChainTxReceipt := new(types.ReceiptForStorage)
	if err := rlp.Decode(bytes.NewReader(data), serviceChainTxReceipt); err != nil {
		logger.Error("Invalid Receipt RLP received from parent chain", "err", err)
		return nil
	}
	return (*types.Receipt)(serviceChainTxReceipt)
}
