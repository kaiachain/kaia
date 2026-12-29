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

package tests

import (
	"math/big"
	"testing"
	"time"

	"github.com/kaiachain/kaia/blockchain"
	"github.com/kaiachain/kaia/blockchain/system"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	addressbookv2 "github.com/kaiachain/kaia/contracts/bindings/addressbookv2"
	"github.com/kaiachain/kaia/crypto"
	"github.com/kaiachain/kaia/crypto/bls"
	"github.com/kaiachain/kaia/log"
	"github.com/kaiachain/kaia/params"
	"github.com/stretchr/testify/require"
)

// Four nodes decide blocks with transactions over the real network, after the
// Permissionless fork and across an epoch boundary. A kaiabft node must import the
// blocks of the other nodes with the result of its speculative execution.
func TestKaiaBFTNetwork(t *testing.T) {
	log.EnableLogForTest(log.LvlCrit, log.LvlWarn)
	const (
		epoch  = params.MinVRankEpoch
		target = epoch + 3
	)
	for _, tc := range []struct {
		name    string
		engines []string
	}{
		{"kaiabft", []string{"kaiabft", "kaiabft", "kaiabft", "kaiabft"}},
		{"mixed", []string{"kaiabft", "istanbul", "kaiabft", "istanbul"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := params.TestKaiaConfig("permissionless")
			config.ChainID = big.NewInt(31337)
			config.VRankEpoch = epoch
			specs := make([]system.ABv2NodeSpec, len(tc.engines))
			for i := range specs {
				key := deriveTestAccount(i)
				blsKey, err := bls.DeriveFromECDSA(key)
				require.NoError(t, err)
				specs[i] = system.ABv2NodeSpec{
					NodeID: crypto.PubkeyToAddress(key.PublicKey),
					BlsInfo: addressbookv2.BlsPublicKeyInfo{
						PublicKey: blsKey.PublicKey().Marshal(),
						Pop:       bls.PopProve(blsKey).Marshal(),
					},
				}
			}
			allocConfig := system.MakeABv2AllocConfig(common.HexToAddress("0xffff"), specs)
			allocConfig.EpochBlockInterval = int64(epoch)
			alloc, err := system.AllocPermissionless(allocConfig, uint64(time.Now().Unix()))
			require.NoError(t, err)

			period := uint64(1)
			ctx, err := newBlockchainTestContext(&blockchainTestOverrides{
				numNodes: len(tc.engines), numAccounts: len(tc.engines) + 1, engineTypes: tc.engines,
				blockPeriod: &period, config: config, alloc: alloc,
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, ctx.Cleanup()) })
			for _, tn := range ctx.nodes {
				require.Eventually(t, func() bool { return tn.node.Server().PeerCount() == len(tc.engines)-1 }, 30*time.Second, 50*time.Millisecond)
			}
			require.NoError(t, ctx.Start())

			sender := len(tc.engines)
			signer := types.LatestSignerForChainID(config.ChainID)
			var txs []common.Hash
			deadline := time.Now().Add(time.Minute)
			for ctx.nodes[0].cn.BlockChain().CurrentBlock().NumberU64() < target {
				require.True(t, time.Now().Before(deadline), "the network does not produce blocks")
				tx, err := types.SignTx(types.NewTransaction(uint64(len(txs)), ctx.accountAddrs[0], common.Big1, params.TxGas,
					big.NewInt(100*params.Gkei), nil), signer, ctx.accountKeys[sender])
				require.NoError(t, err)
				require.NoError(t, ctx.nodes[0].cn.TxPool().AddLocal(tx))
				txs = append(txs, tx.Hash())
				time.Sleep(50 * time.Millisecond)
			}

			for i, tn := range ctx.nodes {
				bc := tn.cn.BlockChain().(*blockchain.BlockChain)
				require.Eventually(t, func() bool {
					return bc.CurrentBlock().NumberU64() >= target
				}, 10*time.Second, 50*time.Millisecond, "node %d", i)
				if tc.engines[i] == "kaiabft" {
					require.NotZero(t, bc.SpeculativeCache().Hits(), "node %d did not use its speculative execution", i)
				}
				for number := uint64(1); number <= target; number++ {
					want := ctx.nodes[0].cn.BlockChain().GetHeaderByNumber(number)
					require.Equal(t, want.Hash(), bc.GetHeaderByNumber(number).Hash(), "node %d, block %d", i, number)
				}
				require.NotNil(t, bc.GetReceiptByTxHash(txs[0]), "node %d", i)
			}
		})
	}
}
