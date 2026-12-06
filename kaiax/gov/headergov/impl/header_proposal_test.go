package impl

import (
	"errors"
	"math/big"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/kaiax/gov"
	"github.com/kaiachain/kaia/kaiax/gov/headergov"
	mock_valset "github.com/kaiachain/kaia/kaiax/valset/mock"
	"github.com/kaiachain/kaia/log"
	"github.com/kaiachain/kaia/work/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// VerifyProposalHeader checks the vote of a proposal against the vote rules.
func TestVerifyProposalHeader(t *testing.T) {
	log.EnableLogForTest(log.LvlCrit, log.LvlCrit)
	other := common.Address{2} // a council member that is not the governing node unless set so
	eoa := common.HexToAddress("0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266")

	tcs := []struct {
		desc           string
		mode           string
		governingNode  common.Address
		permissionless bool
		vote           headergov.VoteData
		proposalErr    error
	}{
		{"param vote from other", "single", other, false, headergov.NewVoteData(validVoter, string(gov.GovernanceUnitPrice), uint64(100)), ErrVotePermissionDenied},
		{"addvalidator from other", "single", other, false, headergov.NewVoteData(validVoter, string(gov.AddValidator), eoa), ErrVotePermissionDenied},
		{"removevalidator from other", "single", other, false, headergov.NewVoteData(validVoter, string(gov.RemoveValidator), eoa), ErrVotePermissionDenied},
		{"governingnode from other", "single", other, false, headergov.NewVoteData(validVoter, string(gov.GovernanceGoverningNode), validVoter), ErrVotePermissionDenied},
		{"param vote from other, permissionless", "single", other, true, headergov.NewVoteData(validVoter, string(gov.GovernanceUnitPrice), uint64(100)), ErrVotePermissionDenied},
		{"param vote from governing node", "single", validVoter, false, headergov.NewVoteData(validVoter, string(gov.GovernanceUnitPrice), uint64(100)), nil},
		{"removevalidator from governing node", "single", validVoter, false, headergov.NewVoteData(validVoter, string(gov.RemoveValidator), eoa), nil},
		{"successor in council", "single", validVoter, false, headergov.NewVoteData(validVoter, string(gov.GovernanceGoverningNode), other), nil},
		{"successor outside council", "single", validVoter, false, headergov.NewVoteData(validVoter, string(gov.GovernanceGoverningNode), common.Address{9}), ErrGovNodeNotInValSetList},
		{"zero successor", "single", validVoter, false, headergov.NewVoteData(validVoter, string(gov.GovernanceGoverningNode), common.Address{}), ErrInvalidKeyValue},
		{"mode none", "none", other, false, headergov.NewVoteData(validVoter, string(gov.GovernanceUnitPrice), uint64(100)), nil},
	}
	for _, tc := range tcs {
		t.Run(tc.desc, func(t *testing.T) {
			config := getTestChainConfig()
			config.Governance.GovernanceMode = tc.mode
			config.Governance.GoverningNode = tc.governingNode
			if tc.permissionless {
				config.PermissionlessCompatibleBlock = common.Big0
			} else {
				config.PermissionlessCompatibleBlock = nil
			}
			h := newHeaderGovModule(t, config)

			// Both the governing node and the voter are council members.
			valSet := mock_valset.NewMockValsetModule(gomock.NewController(t))
			valSet.EXPECT().GetCouncil(gomock.Any()).Return([]common.Address{validVoter, other}, nil).AnyTimes()
			valSet.EXPECT().GetProposer(gomock.Any(), gomock.Any()).Return(validVoter, nil).AnyTimes()
			h.ValSet = valSet

			require.NotNil(t, tc.vote)
			vb, err := tc.vote.ToVoteBytes()
			require.NoError(t, err)
			header := &types.Header{Number: big.NewInt(1), Vote: vb}

			assert.Equal(t, tc.proposalErr, h.VerifyProposalHeader(header, nil))
		})
	}

	t.Run("no vote, genesis and malformed vote", func(t *testing.T) {
		config := getTestChainConfig()
		config.Governance.GoverningNode = other
		h := newHeaderGovModule(t, config)
		assert.NoError(t, h.VerifyProposalHeader(&types.Header{Number: big.NewInt(1)}, nil))

		vb, err := headergov.NewVoteData(validVoter, string(gov.GovernanceUnitPrice), uint64(100)).ToVoteBytes()
		require.NoError(t, err)
		assert.NoError(t, h.VerifyProposalHeader(&types.Header{Number: big.NewInt(0), Vote: vb}, nil))

		assert.Error(t, h.VerifyProposalHeader(&types.Header{Number: big.NewInt(1), Vote: []byte{0x01, 0x02}}, nil))
	})
}

// PrepareHeader writes the first queued vote that a proposal may carry and removes the queued
// votes before it that break a vote rule.
func TestPrepareHeader_SelectsCastableVote(t *testing.T) {
	log.EnableLogForTest(log.LvlCrit, log.LvlCrit)
	var (
		eoa          = common.HexToAddress("0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266")
		fromOther    = headergov.NewVoteData(common.Address{2}, string(gov.GovernanceUnitPrice), uint64(1))
		badSuccessor = headergov.NewVoteData(validVoter, string(gov.GovernanceGoverningNode), common.Address{9})
		badBound     = headergov.NewVoteData(validVoter, string(gov.Kip71LowerBoundBaseFee), uint64(1e18))
		addVal       = headergov.NewVoteData(validVoter, string(gov.AddValidator), eoa)
		castable     = headergov.NewVoteData(validVoter, string(gov.GovernanceUnitPrice), uint64(100))
	)
	newModule := func(t *testing.T, permissionless bool) *headerGovModule {
		config := getTestChainConfig()
		config.Governance.GoverningNode = validVoter
		config.PermissionlessCompatibleBlock = nil
		if permissionless {
			config.PermissionlessCompatibleBlock = common.Big0
		}
		return newHeaderGovModule(t, config)
	}
	prepare := func(t *testing.T, h *headerGovModule) []byte {
		header := &types.Header{Number: big.NewInt(1)}
		require.NoError(t, h.PrepareHeader(header))
		return header.Vote
	}
	bytesOf := func(v headergov.VoteData) []byte {
		b, err := v.ToVoteBytes()
		require.NoError(t, err)
		return b
	}

	t.Run("vote from a non-governing voter is dropped", func(t *testing.T) {
		h := newModule(t, false)
		h.PushMyVotes(fromOther)
		h.PushMyVotes(castable)
		assert.Equal(t, bytesOf(castable), prepare(t, h))
		assert.Equal(t, []headergov.VoteData{castable}, h.myVotesSnapshot())
	})
	t.Run("deprecated vote is dropped", func(t *testing.T) {
		h := newModule(t, true)
		h.PushMyVotes(addVal)
		h.PushMyVotes(castable)
		assert.Equal(t, bytesOf(castable), prepare(t, h))
		assert.Equal(t, []headergov.VoteData{castable}, h.myVotesSnapshot())
	})
	t.Run("inconsistent votes are dropped", func(t *testing.T) {
		h := newModule(t, false)
		h.PushMyVotes(badSuccessor)
		h.PushMyVotes(badBound)
		h.PushMyVotes(castable)
		assert.Equal(t, bytesOf(castable), prepare(t, h))
		assert.Equal(t, []headergov.VoteData{castable}, h.myVotesSnapshot())
	})
	t.Run("vote is kept when the council lookup fails", func(t *testing.T) {
		h := newModule(t, false)
		valSet := mock_valset.NewMockValsetModule(gomock.NewController(t))
		gomock.InOrder(
			valSet.EXPECT().GetCouncil(uint64(1)).Return(nil, errors.New("lookup failed")),
			valSet.EXPECT().GetCouncil(uint64(1)).Return([]common.Address{validVoter}, nil).AnyTimes(),
		)
		h.ValSet = valSet
		handover := headergov.NewVoteData(validVoter, string(gov.GovernanceGoverningNode), validVoter)
		h.PushMyVotes(handover)

		assert.Empty(t, prepare(t, h))
		assert.Equal(t, []headergov.VoteData{handover}, h.myVotesSnapshot())
		assert.Equal(t, bytesOf(handover), prepare(t, h))
	})
	t.Run("vote is kept when the prepared height is stale", func(t *testing.T) {
		// The chain moved to block 1 while block 1 was still being prepared. The successor is
		// a council member only from block 2, the next block of the current head.
		h := newModule(t, false)
		newcomer := common.Address{7}
		chain := mocks.NewMockBlockChain(gomock.NewController(t))
		chain.EXPECT().CurrentBlock().Return(types.NewBlockWithHeader(&types.Header{Number: big.NewInt(1)})).AnyTimes()
		h.Chain = chain
		valSet := mock_valset.NewMockValsetModule(gomock.NewController(t))
		valSet.EXPECT().GetCouncil(uint64(1)).Return([]common.Address{validVoter}, nil).AnyTimes()
		valSet.EXPECT().GetCouncil(uint64(2)).Return([]common.Address{validVoter, newcomer}, nil).AnyTimes()
		h.ValSet = valSet
		handover := headergov.NewVoteData(validVoter, string(gov.GovernanceGoverningNode), newcomer)
		h.PushMyVotes(handover)

		assert.Empty(t, prepare(t, h))
		assert.Equal(t, []headergov.VoteData{handover}, h.myVotesSnapshot())
	})
	t.Run("nothing castable", func(t *testing.T) {
		h := newModule(t, false)
		h.PushMyVotes(fromOther)
		h.PushMyVotes(badBound)
		assert.Empty(t, prepare(t, h))
		assert.Empty(t, h.myVotesSnapshot())
	})
}

// The vote API rejects a governing node handover to an address outside the council.
func TestVoteGoverningNodeSuccessor(t *testing.T) {
	log.EnableLogForTest(log.LvlCrit, log.LvlCrit)
	config := getTestChainConfig()
	config.PermissionlessCompatibleBlock = nil
	config.Governance.GoverningNode = validVoter
	api := NewHeaderGovAPI(newHeaderGovModule(t, config))

	_, err := api.Vote(string(gov.GovernanceGoverningNode), common.Address{9}.Hex())
	assert.Equal(t, ErrGovNodeNotInValSetList, err)
	_, err = api.Vote(string(gov.GovernanceGoverningNode), validVoter.Hex())
	assert.NoError(t, err)
}
