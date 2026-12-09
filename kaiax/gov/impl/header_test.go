package impl

import (
	"errors"
	"math/big"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/kaiax"
	mock_headergov "github.com/kaiachain/kaia/kaiax/gov/headergov/mock"
	"github.com/stretchr/testify/assert"
)

// The gov module registered as a header module forwards proposal checks to header governance.
func TestGovModuleVerifyProposalHeader(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	var (
		hgm    = mock_headergov.NewMockHeaderGovModule(ctrl)
		header = &types.Header{Number: big.NewInt(1)}
		want   = errors.New("refused")
	)
	hgm.EXPECT().VerifyProposalHeader(header, nil).Return(want).Times(1)

	var m kaiax.HeaderModule = &GovModule{Hgm: hgm}
	pm, ok := m.(kaiax.ProposalHeaderModule)
	assert.True(t, ok)
	assert.Equal(t, want, pm.VerifyProposalHeader(header, nil))
}
