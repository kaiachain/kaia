package backend

import (
	"errors"
	"math/big"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kaiachain/kaia/blockchain"
	"github.com/kaiachain/kaia/blockchain/state"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus"
	"github.com/kaiachain/kaia/crypto"
	"github.com/kaiachain/kaia/event"
	"github.com/kaiachain/kaia/params"
	"github.com/kaiachain/kaia/work"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gatedExecutor holds the first Execute until release is closed and records
// every block that starts or finishes. It stops each submission before Seal unless seal is set.
type gatedExecutor struct {
	consensus.Executor
	*gate
}

type gate struct {
	calls, active, overlaps atomic.Int32
	panicFirst, seal        bool
	started                 chan uint64
	executing, release      chan struct{}
	blocks                  chan *types.Block
}

func (e *gatedExecutor) Clone() consensus.Executor {
	return &gatedExecutor{e.Executor.Clone(), e.gate}
}

func (e *gatedExecutor) ResetWithState(s *state.StateDB, h *types.Header) error {
	if e.active.Add(1) > 1 {
		e.overlaps.Add(1)
	}
	e.started <- h.Number.Uint64()
	return e.Executor.ResetWithState(s, h)
}

func (e *gatedExecutor) Execute(txs *types.TransactionsByPriceAndNonce, mux *event.TypeMux) (*consensus.ExecutionResult, error) {
	if e.calls.Add(1) == 1 {
		close(e.executing)
		<-e.release
		if e.panicFirst {
			e.active.Add(-1)
			panic("execution failed")
		}
	}
	return e.Executor.Execute(txs, mux)
}

func (e *gatedExecutor) FinalizeState(result *consensus.ExecutionResult) (*types.Block, error) {
	defer e.active.Add(-1)
	block, err := e.Executor.FinalizeState(result)
	if err != nil {
		return nil, err
	}
	e.blocks <- block
	if e.seal {
		return block, nil
	}
	return nil, errors.New("captured before sealing")
}

func TestSubmitTransactionsExecutesOneBlockAtATime(t *testing.T) {
	for _, tc := range []struct {
		name       string
		parents    []int // parent height of each submission
		panicFirst bool
		want       []int // submissions that must produce a block
	}{
		{name: "next heights", parents: []int{0, 1, 2}, want: []int{0, 2}},
		{name: "same height again", parents: []int{0, 1, 1, 1}, want: []int{0, 3}},
		{name: "first execution panics", parents: []int{0, 1}, panicFirst: true, want: []int{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, err := crypto.GenerateKey()
			require.NoError(t, err)
			sender := crypto.PubkeyToAddress(key.PublicKey)
			chain, engine := newBlockChain(t, 1, blockchain.GenesisAlloc{
				sender: {Balance: new(big.Int).Mul(big.NewInt(1e18), big.NewInt(100))},
			})
			defer chain.Stop()
			require.NoError(t, engine.Stop())

			heads := []*types.Block{chain.CurrentBlock()}
			for i := 0; i < 2; i++ {
				b := makeBlockWithSeal(chain, engine, heads[i])
				_, err := chain.InsertChain(types.Blocks{b})
				require.NoError(t, err)
				heads = append(heads, b)
			}

			g := &gate{
				panicFirst: tc.panicFirst, started: make(chan uint64, 8), blocks: make(chan *types.Block, 8),
				executing: make(chan struct{}), release: make(chan struct{}),
			}
			engine.executor = &gatedExecutor{work.NewDefaultExecutor(chain.Config(), chain, engine.address, chain.VMConfig()), g}
			mux := new(event.TypeMux)
			defer mux.Stop()

			// Each submission carries its own transaction, so a block shows which submission built it.
			var txs []*types.Transaction
			var results []<-chan *consensus.ExecutionResult
			for i, height := range tc.parents {
				parent := heads[height]
				header := makeHeader(parent, chain.Config())
				require.NoError(t, chain.PrepareHeader(header))
				signer := types.MakeSigner(chain.Config(), header.Number)
				tx, err := types.SignTx(types.NewTransaction(0, common.BigToAddress(big.NewInt(int64(0x1234+i))), common.Big1, params.TxGas, big.NewInt(25e9), nil), signer, key)
				require.NoError(t, err)
				s, err := chain.StateAt(parent.Root())
				require.NoError(t, err)
				require.NoError(t, chain.Processor().InitializeState(header, s))
				txs = append(txs, tx)
				results = append(results, engine.SubmitTransactions(types.NewTransactionsByPriceAndNonce(signer,
					map[common.Address]types.Transactions{sender: {tx}}, header.BaseFee), s, header, mux))
				if i == 0 {
					<-g.executing
					<-g.started
				}
			}

			// No other submission may start while the first one executes.
			select {
			case n := <-g.started:
				t.Errorf("block %d started while block 1 was executing", n)
			case <-time.After(200 * time.Millisecond):
			}
			close(g.release)
			for i, ch := range results {
				select {
				case <-ch:
				case <-time.After(10 * time.Second):
					t.Fatalf("submission %d did not finish", i)
				}
			}

			assert.Zero(t, g.overlaps.Load())
			require.Len(t, g.blocks, len(tc.want))
			for _, i := range tc.want {
				block, parent := <-g.blocks, heads[tc.parents[i]]
				assert.Equal(t, parent.NumberU64()+1, block.NumberU64())
				assert.Equal(t, parent.Hash(), block.ParentHash())
				require.Len(t, block.Transactions(), 1)
				assert.Equal(t, txs[i].Hash(), block.Transactions()[0].Hash())
			}
		})
	}
}

func TestSubmitTransactionsSealsOnlyLatestBlock(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	chain, engine := newBlockChain(t, 1, blockchain.GenesisAlloc{
		sender: {Balance: new(big.Int).Mul(big.NewInt(1e18), big.NewInt(100))},
	})
	defer chain.Stop()
	defer engine.Stop()

	g := &gate{
		seal: true, started: make(chan uint64, 2), blocks: make(chan *types.Block, 2),
		executing: make(chan struct{}), release: make(chan struct{}),
	}
	engine.executor = &gatedExecutor{work.NewDefaultExecutor(chain.Config(), chain, engine.address, chain.VMConfig()), g}
	mux := new(event.TypeMux)
	defer mux.Stop()

	parent := chain.CurrentBlock()
	submit := func(to int64) (*types.Transaction, <-chan *consensus.ExecutionResult) {
		header := makeHeader(parent, chain.Config())
		require.NoError(t, chain.PrepareHeader(header))
		signer := types.MakeSigner(chain.Config(), header.Number)
		tx, err := types.SignTx(types.NewTransaction(0, common.BigToAddress(big.NewInt(to)), common.Big1, params.TxGas, big.NewInt(25e9), nil), signer, key)
		require.NoError(t, err)
		s, err := chain.StateAt(parent.Root())
		require.NoError(t, err)
		require.NoError(t, chain.Processor().InitializeState(header, s))
		return tx, engine.SubmitTransactions(types.NewTransactionsByPriceAndNonce(signer,
			map[common.Address]types.Transactions{sender: {tx}}, header.BaseFee), s, header, mux)
	}
	wait := func(ch <-chan *consensus.ExecutionResult) *consensus.ExecutionResult {
		select {
		case result := <-ch:
			return result
		case <-time.After(10 * time.Second):
			t.Fatal("submission did not finish")
			return nil
		}
	}

	// The second submission arrives while the first one executes.
	_, first := submit(0x1234)
	<-g.executing
	tx, second := submit(0x1235)
	close(g.release)

	assert.Nil(t, wait(first), "replaced block was sealed")
	result := wait(second)
	require.NotNil(t, result)
	require.Len(t, result.Block.Transactions(), 1)
	assert.Equal(t, tx.Hash(), result.Block.Transactions()[0].Hash())
	assert.Len(t, g.blocks, 2)
}
