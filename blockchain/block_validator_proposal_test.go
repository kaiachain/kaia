package blockchain

import (
	"errors"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/blockchain/vm"
	"github.com/kaiachain/kaia/consensus/faker"
	"github.com/kaiachain/kaia/kaiax"
	"github.com/kaiachain/kaia/kaiax/gov"
	mock_gov "github.com/kaiachain/kaia/kaiax/gov/mock"
	"github.com/kaiachain/kaia/params"
	"github.com/kaiachain/kaia/storage/database"
	"github.com/stretchr/testify/assert"
)

var errProposalOnly = errors.New("proposal-only rule")

type proposalOnlyModule struct{ calls int }

func (*proposalOnlyModule) VerifyHeader(*types.Header, *types.Header) error { return nil }
func (*proposalOnlyModule) PrepareHeader(*types.Header) error               { return nil }
func (m *proposalOnlyModule) VerifyProposalHeader(*types.Header, *types.Header) error {
	m.calls++
	return errProposalOnly
}

var _ kaiax.ProposalHeaderModule = (*proposalOnlyModule)(nil)

// Proposal-only header rules run when a consensus proposal is admitted, and never when a
// finalized header is imported.
func TestProposalHeaderModulesRunOnProposalPathOnly(t *testing.T) {
	config := params.TestKaiaConfig("kore").Copy()
	var (
		testdb  = database.NewMemoryDBManager()
		genesis = (&Genesis{Config: config}).MustCommit(testdb)
		sealer  = faker.NewFaker()
	)
	blocks, _ := GenerateChain(config, genesis, sealer, testdb, 1, nil)
	chain, _ := NewBlockChain(testdb, nil, config, sealer, vm.Config{})
	t.Cleanup(chain.Stop)

	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	mGov := mock_gov.NewMockGovModule(ctrl)
	mGov.EXPECT().GetParamSet(gomock.Any()).Return(gov.ParamSet{}).AnyTimes()

	module := &proposalOnlyModule{}
	validator := &BlockValidator{config: chain.Config(), hc: chain, mGov: mGov, sealer: reachedSealsSealer{}, headerModules: []kaiax.HeaderModule{module}}

	header := types.CopyHeader(blocks[0].Header())
	assert.ErrorIs(t, validator.ValidateHeader(header), errReachedSeals)
	assert.Equal(t, 0, module.calls)

	assert.ErrorIs(t, validator.ValidateProposalHeader(header), errProposalOnly)
	assert.Equal(t, 1, module.calls)
}
