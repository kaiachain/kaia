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

package kaiabft

import (
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"testing"
	"testing/synctest"

	"github.com/golang/mock/gomock"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus"
	"github.com/kaiachain/kaia/consensus/bft"
	"github.com/kaiachain/kaia/consensus/istanbul"
	"github.com/kaiachain/kaia/crypto"
	"github.com/kaiachain/kaia/kaiax/gov"
	gov_mock "github.com/kaiachain/kaia/kaiax/gov/mock"
	"github.com/kaiachain/kaia/kaiax/valset"
	valset_mock "github.com/kaiachain/kaia/kaiax/valset/mock"
	"github.com/kaiachain/kaia/networks/p2p"
	"github.com/kaiachain/kaia/params"
	"github.com/kaiachain/kaia/rlp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A PRE-PREPARE whose proposal number differs from its view sequence
// is invalid.
func TestPreprepareNumberMustMatchView(t *testing.T) {
	b, key := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	self := crypto.PubkeyToAddress(key.PublicKey)
	m := newTestMachine(b, 10, 0, nil, []common.Address{self})
	m.state = stateAcceptRequest
	m.proposer = self

	pp := &bft.Preprepare{View: &bft.View{Sequence: big.NewInt(10), Round: big.NewInt(0)}, Proposal: newEmptyBlock(9, common.Hash{1})}
	err := m.handlePreprepare(&wireMessage{Code: bft.MsgPreprepare, Msg: mustEncode(t, pp)}, self)
	assert.ErrorIs(t, err, bft.ErrInvalidMessage)
}

// Only a message for the current view and block counts, and only from a sender that
// may send it. Any other message changes nothing, except that one of a later view
// waits for its view.
func TestMessageAdmission(t *testing.T) {
	keys, addrs := make([]*ecdsa.PrivateKey, 3), make([]common.Address, 3)
	for i := range keys {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		keys[i], addrs[i] = key, crypto.PubkeyToAddress(key.PublicKey)
	}
	const proposer, member, outsider = 0, 1, 2 // the outsider is qualified, but not in the committee
	parent, other := common.Hash{1}, common.Hash{2}
	block := newEmptyBlock(10, parent)
	subject := func(seq, round int64, digest, prevHash common.Hash) *bft.Subject {
		return &bft.Subject{View: &bft.View{Sequence: big.NewInt(seq), Round: big.NewInt(round)}, Digest: digest, PrevHash: prevHash}
	}

	impossible := subject(0, 0, common.Hash{}, parent)
	impossible.View.Sequence.Lsh(common.Big1, 64)

	type message struct {
		name   string
		code   uint64
		sender int
		sub    *bft.Subject // nil if the content cannot be decoded
		want   error
	}
	tests := []message{
		{"PRE-PREPARE of another member", bft.MsgPreprepare, member, subject(10, 1, block.Hash(), parent), errNotFromProposer},
		{"PRE-PREPARE of a later round", bft.MsgPreprepare, proposer, subject(10, 2, block.Hash(), parent), errFutureMessage},
		{"undecodable PRE-PREPARE", bft.MsgPreprepare, proposer, nil, bft.ErrInvalidMessage},
		{"ROUND CHANGE of a member", bft.MsgRoundChange, member, subject(10, 1, common.Hash{}, parent), nil},
		{"ROUND CHANGE from outside the committee", bft.MsgRoundChange, outsider, subject(10, 2, common.Hash{}, parent), errNotFromCommittee},
		{"ROUND CHANGE on another parent", bft.MsgRoundChange, member, subject(10, 2, common.Hash{}, other), errInconsistentSubject},
		{"ROUND CHANGE of a past round", bft.MsgRoundChange, member, subject(10, 0, common.Hash{}, parent), errOldMessage},
		{"ROUND CHANGE of a past height", bft.MsgRoundChange, member, subject(9, 2, common.Hash{}, parent), errOldMessage},
		{"ROUND CHANGE of a later height", bft.MsgRoundChange, member, subject(11, 0, common.Hash{}, parent), errFutureMessage},
		{"ROUND CHANGE of an impossible height", bft.MsgRoundChange, member, impossible, bft.ErrInvalidMessage},
		{"undecodable ROUND CHANGE", bft.MsgRoundChange, member, nil, bft.ErrInvalidMessage},
	}
	for code, name := range map[uint64]string{bft.MsgPrepare: "PREPARE", bft.MsgCommit: "COMMIT"} {
		tests = append(tests,
			message{name + " of a member", code, member, subject(10, 1, block.Hash(), parent), nil},
			message{name + " from outside the committee", code, outsider, subject(10, 1, block.Hash(), parent), errNotFromCommittee},
			message{name + " for another block", code, member, subject(10, 1, other, parent), errInconsistentSubject},
			message{name + " on another parent", code, member, subject(10, 1, block.Hash(), other), errInconsistentSubject},
			message{name + " of a past round", code, member, subject(10, 0, block.Hash(), parent), errOldMessage},
			message{name + " of a later round", code, member, subject(10, 2, block.Hash(), parent), errFutureMessage},
			message{name + " of a past height", code, member, subject(9, 1, block.Hash(), parent), errOldMessage},
			message{name + " of a later height", code, member, subject(11, 1, block.Hash(), parent), errFutureMessage},
			message{"undecodable " + name, code, member, nil, bft.ErrInvalidMessage},
		)
	}
	for _, cfg := range []*params.ChainConfig{legacyConfig(), permissionlessConfig()} {
		for _, tc := range tests {
			t.Run(fmt.Sprintf("%s/permissionless=%v", tc.name, cfg.PermissionlessCompatibleBlock != nil), func(t *testing.T) {
				b, _ := newTestBackend(t, &fakeChain{cfg: cfg, current: newEmptyBlock(9, common.Hash{})})
				m := newTestMachine(b, 10, 1, block, []common.Address{b.address, addrs[proposer], addrs[member]})
				m.qualified = valset.NewAddressSet([]common.Address{b.address, addrs[proposer], addrs[member], addrs[outsider]})
				m.prepares, m.commits = newMessageSet(m.qualified), newMessageSet(m.qualified)
				m.proposer, m.parentHash = addrs[proposer], parent

				src := addrs[tc.sender]
				msg := &wireMessage{Code: tc.code, Msg: []byte{0xff}, Address: src}
				if tc.sub != nil {
					msg.Msg = mustEncode(t, tc.sub)
					if tc.code == bft.MsgCommit {
						msg.CommittedSeal = sealOver(t, keys[tc.sender], b.committedSealPreimage(tc.sub.View, tc.sub.Digest))
					}
				}
				if tc.code == bft.MsgPreprepare {
					m.state, m.preprepare = stateAcceptRequest, nil
					if tc.sub != nil {
						msg.Msg = mustEncode(t, &bft.Preprepare{View: tc.sub.View, Proposal: block})
					}
				}

				err := m.handleCheckedMsg(msg, src)
				if tc.want == nil {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, tc.want)
				}
				counted := m.prepares.Size() + m.commits.Size()
				if m.maxRoundChangeRound(1) != nil {
					counted++
				}
				retained := queuedMessages(m, src) + len(m.backlogPreprepares)
				require.Equal(t, tc.want == nil, counted == 1, "counted")
				require.Equal(t, tc.want == errFutureMessage, retained == 1, "retained")
				require.Equal(t, big.NewInt(1), m.round)
				if tc.code == bft.MsgPreprepare {
					require.Nil(t, m.preprepare)
				}
			})
		}
	}
}

// A node that waits for a round change has left its round. It keeps the votes of that
// round but does not count them.
func TestVotesWhileWaitingForRoundChange(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig(), current: newEmptyBlock(9, common.Hash{})})
	member, block := common.Address{1}, newEmptyBlock(10, common.Hash{1})
	m := newTestMachine(b, 10, 1, block, []common.Address{b.address, member})
	m.waitingForRoundChange = true
	for i, code := range []uint64{bft.MsgPrepare, bft.MsgCommit} {
		msg := &wireMessage{Code: code, Msg: mustEncode(t, m.subject()), Address: member}
		require.ErrorIs(t, m.handleCheckedMsg(msg, member), errFutureMessage)
		require.Equal(t, i+1, queuedMessages(m, member))
	}
	require.Zero(t, m.prepares.Size()+m.commits.Size())
}

// A message counts only if a qualified validator signed it in its own name.
func TestMessageSigner(t *testing.T) {
	chain := &fakeChain{cfg: permissionlessConfig(), current: newEmptyBlock(9, common.Hash{})}
	block := newEmptyBlock(10, common.Hash{1})
	b, _ := newTestBackend(t, chain)
	member, _ := newTestBackend(t, chain)
	outsider, _ := newTestBackend(t, chain)
	m := newTestMachine(b, 10, 0, block, []common.Address{b.address, member.address})
	prepare := func(signer *backend, sender common.Address) []byte {
		msg := &wireMessage{Hash: block.ParentHash(), Code: bft.MsgPrepare, Msg: mustEncode(t, m.subject()), Address: sender}
		data, err := msg.PayloadNoSigForFork(b.isPermissionlessAt)
		require.NoError(t, err)
		msg.Signature, err = signer.sign(data)
		require.NoError(t, err)
		payload, err := msg.PayloadForFork(b.isPermissionlessAt)
		require.NoError(t, err)
		return payload
	}
	require.ErrorIs(t, m.handleMsg(prepare(outsider, outsider.address)), istanbul.ErrUnauthorizedAddress)
	require.ErrorIs(t, m.handleMsg(prepare(outsider, member.address)), istanbul.ErrUnauthorizedAddress)
	require.ErrorIs(t, m.handleMsg(prepare(member, b.address)), bft.ErrInvalidSigner)
	require.Zero(t, m.prepares.Size())
	require.NoError(t, m.handleMsg(prepare(member, member.address)))
	require.Equal(t, 1, m.prepares.Size())
}

// The same message arrives from several peers. Only the first copy is handled.
// Nothing reaches the state machine from a stopped engine or from bytes that cannot be
// decoded.
func TestRepeatedMessageIsDropped(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	events := b.eventMux.Subscribe(messageEvent{})
	defer events.Unsubscribe()
	handle := func(peer common.Address, code uint64, value any) (isNew, handled bool, err error) {
		size, reader, err := rlp.EncodeToReader(value)
		require.NoError(t, err)
		done := make(chan struct{})
		go func() {
			defer close(done)
			handled, err = b.HandleMsg(peer, p2p.Msg{Code: code, Size: uint32(size), Payload: reader})
		}()
		select {
		case <-events.Chan():
			isNew = true
			<-done
		case <-done:
		}
		return isNew, handled, err
	}
	receive := func(peer common.Address, payload string) bool {
		isNew, handled, err := handle(peer, consensus.ConsensusMsgCode, &bft.ConsensusMsg{Payload: []byte(payload)})
		require.NoError(t, err)
		require.True(t, handled)
		return isNew
	}
	_, _, err := handle(common.Address{1}, consensus.ConsensusMsgCode, &bft.ConsensusMsg{Payload: []byte("vote")})
	require.ErrorIs(t, err, errStoppedEngine)
	b.coreStarted.Store(true)
	isNew, _, err := handle(common.Address{1}, consensus.ConsensusMsgCode, "not an envelope")
	require.ErrorIs(t, err, errDecodeFailed)
	require.False(t, isNew)
	isNew, handled, err := handle(common.Address{1}, consensus.ConsensusMsgCode+1, "for another handler")
	require.NoError(t, err)
	require.False(t, isNew || handled)

	require.True(t, receive(common.Address{1}, "vote"))
	require.False(t, receive(common.Address{1}, "vote"))
	require.False(t, receive(common.Address{2}, "vote"))
	require.True(t, receive(common.Address{2}, "another vote"))
}

// gossipPeers records which peers get a message.
type gossipPeers struct {
	consensus.Broadcaster
	received chan common.Address
}

type gossipPeer struct {
	consensus.Peer
	addr     common.Address
	received chan common.Address
}

func (g *gossipPeers) FindCNPeers(targets map[common.Address]bool) map[common.Address]consensus.Peer {
	peers := make(map[common.Address]consensus.Peer)
	for addr := range targets {
		peers[addr] = &gossipPeer{addr: addr, received: g.received}
	}
	return peers
}

func (p *gossipPeer) Send(uint64, any) error {
	p.received <- p.addr
	return nil
}

// A committee member relays a message to the other members, except to one that already
// has it. Other nodes relay nothing.
func TestGossipTargets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, member := range []bool{true, false} {
			b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
			committee := []common.Address{{1}, {2}, {3}}
			if member {
				committee = append(committee, b.address)
			}
			useValidators(t, b, committee[0], committee...)
			b.currentView.Store(&bft.View{Sequence: big.NewInt(10), Round: common.Big0})
			peers := &gossipPeers{received: make(chan common.Address, 10)}
			b.broadcaster = peers
			b.coreStarted.Store(true)

			payload := []byte("vote")
			size, reader, err := rlp.EncodeToReader(&bft.ConsensusMsg{Payload: payload})
			require.NoError(t, err)
			_, err = b.HandleMsg(committee[1], p2p.Msg{Code: consensus.ConsensusMsgCode, Size: uint32(size), Payload: reader})
			require.NoError(t, err)

			var want, got []common.Address
			if member {
				want = []common.Address{committee[0], committee[2]}
			}
			for range 2 { // the second call has nobody left to send to
				b.gossipSubPeer(common.Hash{1}, payload)
				synctest.Wait()
			}
			for len(peers.received) > 0 {
				got = append(got, <-peers.received)
			}
			require.ElementsMatch(t, want, got)
		}
	})
}

func TestCheckMessageRoundRange(t *testing.T) {
	b, key := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	m := newTestMachine(b, 10, 0, nil, []common.Address{crypto.PubkeyToAddress(key.PublicKey)})
	huge := new(big.Int).Lsh(big.NewInt(1), 64)
	for _, code := range []uint64{bft.MsgPreprepare, bft.MsgPrepare, bft.MsgCommit, bft.MsgRoundChange} {
		assert.ErrorIs(t, m.checkMessage(code, &bft.View{Sequence: big.NewInt(10), Round: huge}), bft.ErrInvalidMessage, "code %d", code)
	}
}

// The quorum is computed over the committee actually selected, not
// the governance CommitteeSize parameter.
func TestQuorumUsesSelectedCommittee(t *testing.T) {
	ctrl := gomock.NewController(t)
	b, _ := newTestBackend(t, &fakeChain{cfg: permissionlessConfig()})
	vals := make([]common.Address, 7)
	for i := range vals {
		vals[i] = common.BigToAddress(big.NewInt(int64(i + 1)))
	}
	mValset := valset_mock.NewMockValsetModule(ctrl)
	mValset.EXPECT().GetCouncil(uint64(10)).Return(vals, nil)
	mValset.EXPECT().GetDemotedValidators(uint64(10)).Return(nil, nil)
	mValset.EXPECT().GetCommittee(uint64(10), uint64(0)).Return(vals, nil)
	mValset.EXPECT().GetProposer(uint64(10), uint64(0)).Return(vals[0], nil)
	mGov := gov_mock.NewMockGovModule(ctrl)
	mGov.EXPECT().GetParamSet(gomock.Any()).Return(gov.ParamSet{CommitteeSize: 2}).AnyTimes()
	b.RegisterKaiaxModules(mGov, mValset)

	m := newMachine(b)
	_, committee, _, required, f, err := m.getRoundCommitteeState(10, 0)
	require.NoError(t, err)
	assert.Equal(t, 7, committee.Len())
	assert.Equal(t, 5, required) // ceil(2*7/3)
	assert.Equal(t, 2, f)        // ceil(7/3)-1
}
