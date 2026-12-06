package backend

import (
	"crypto/ecdsa"
	"testing"

	"github.com/kaiachain/kaia/blockchain"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus/istanbul"
	"github.com/kaiachain/kaia/crypto"
	"github.com/kaiachain/kaia/crypto/bls"
	"github.com/kaiachain/kaia/kaiax/gov"
	"github.com/kaiachain/kaia/kaiax/gov/headergov"
	headergov_impl "github.com/kaiachain/kaia/kaiax/gov/headergov/impl"
	"github.com/kaiachain/kaia/params"
	"github.com/stretchr/testify/require"
)

// backend.Verify checks the header vote of a proposal through the block validator and the
// registered gov module. The test backend makes node 0 the governing node in single mode.
func TestVerifyProposalVoteAuthority(t *testing.T) {
	setNodeKeys(2, nil)
	chain, engine := newBlockChain(t, 2, governanceMode("single"), permissionlessCompatibleBlock(nil))
	defer chain.Stop()
	defer engine.Stop()
	require.Equal(t, addrs[0], govModuleOf(engine).GetParamSet(1).GoverningNode)

	voteOf := func(voter common.Address) []byte {
		vb, err := headergov.NewVoteData(voter, string(gov.GovernanceUnitPrice), uint64(100)).ToVoteBytes()
		require.NoError(t, err)
		return vb
	}

	t.Run("vote from the governing node", func(t *testing.T) {
		block := makeBlockWithoutSealAndModifiedHeader(chain, engine, chain.Genesis(), func(h *types.Header) {
			h.Vote = voteOf(addrs[0])
		})
		proposal, err := engine.updateBlock(block)
		require.NoError(t, err)
		_, err = engine.Verify(proposal)
		require.NoError(t, err)
	})

	t.Run("vote from another validator", func(t *testing.T) {
		blsKey, err := bls.DeriveFromECDSA(nodeKeys[1])
		require.NoError(t, err)
		proposal := sealProposalWithVote(t, chain, nodeKeys[1], blsKey, voteOf(addrs[1]))

		author, err := engine.sealer.Author(proposal.Header())
		require.NoError(t, err)
		require.Equal(t, addrs[1], author)

		_, err = engine.Verify(proposal)
		require.ErrorIs(t, err, headergov_impl.ErrVotePermissionDenied)
	})
}

// sealProposalWithVote builds the next proposal authored by authorKey, carrying vote.
func sealProposalWithVote(t *testing.T, chain *blockchain.BlockChain, authorKey *ecdsa.PrivateKey, authorBlsKey bls.SecretKey, vote []byte) *types.Block {
	t.Helper()

	parent := chain.CurrentBlock()
	header := makeHeader(parent, chain.Config())
	require.NoError(t, chain.PrepareHeader(header))
	header.Vote = vote

	// Re-derive the Randao fields under the author's BLS key.
	msg := common.BytesToHash(header.Number.Bytes())
	header.RandomReveal = bls.Sign(authorBlsKey, msg.Bytes()).Marshal()
	var prevMixHash []byte
	if chain.Config().IsRandaoForkBlockParent(parent.Number()) {
		prevMixHash = append([]byte(nil), params.ZeroMixHash...)
	} else {
		prevMixHash = append([]byte(nil), parent.Header().MixHash...)
	}
	revealHash := crypto.Keccak256(header.RandomReveal)
	header.MixHash = make([]byte, 32)
	for i := range 32 {
		header.MixHash[i] = prevMixHash[i] ^ revealHash[i]
	}

	state, err := chain.StateAt(parent.Root())
	require.NoError(t, err)
	block, err := chain.Processor().FinalizeState(header, state, nil, nil)
	require.NoError(t, err)

	sealed := block.Header()
	s := istanbul.NewSealerImpl(authorKey)
	seal, err := s.MakeAuthorSeal(sealed)
	require.NoError(t, err)
	require.NoError(t, s.WriteAuthorSeal(sealed, seal))
	return block.WithSeal(sealed)
}
