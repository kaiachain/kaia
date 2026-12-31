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
	"errors"
	"fmt"
	"math/big"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus/bft"
	"github.com/kaiachain/kaia/consensus/istanbul"
	"github.com/kaiachain/kaia/crypto"
	"github.com/kaiachain/kaia/params"
	"github.com/kaiachain/kaia/rlp"
	"github.com/stretchr/testify/require"
)

// splitLock makes a split lock at height 1: some nodes lock X, and the next
// proposer does not. The round-0 proposer A sends Y to the next proposer B and X
// to C and D. A votes only for X and withholds every COMMIT, so C and D lock X
// while it stays undecided and B never locks.
func splitLock(t *testing.T, s *recoveryNet) (x *types.Block) {
	a := s.nodes[0]
	x = a.proposal(1)
	y := a.proposal(2)
	require.NotEqual(t, x.Hash(), y.Hash())
	s.equivocate(0, []int{1}, viewAt(1, 0), y)
	s.drop(bft.MsgPrepare, []int{0}, []int{1})
	s.drop(bft.MsgCommit, []int{0}, s.all())
	// A builds X itself from the request; the others' requests are not proposed.
	s.enqueue(netDelivery{kind: deliverRequest, from: 0, to: 0, request: x})
	for _, id := range []int{1, 2, 3} {
		s.enqueue(netDelivery{kind: deliverRequest, from: id, to: id, request: s.nodes[id].proposal(1)})
	}
	s.drain()
	for _, n := range s.nodes {
		n.requireUncommitted(1)
	}
	return x
}

// B must learn X from the certificates that C and D attach to their ROUND
// CHANGEs, and propose it again although B never locked it.
func TestRecoverySplitLockPreparedCertificate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newRecoveryNet(t, 4, permissionlessConfig())
		x := splitLock(t, s)
		b := s.nodes[1]
		for _, id := range []int{2, 3} {
			n := s.nodes[id]
			require.Equal(t, x.Hash(), n.m.lockedHash)
			cert := n.m.preparedCertificate
			require.NotNil(t, cert)
			require.Equal(t, int64(0), cert.View.Round.Int64())
			require.GreaterOrEqual(t, len(cert.Messages), 3, "the certificate carries a quorum of signed votes")
			require.NoError(t, b.m.verifyPreparedCertificate(cert, viewAt(1, 1)))
		}
		require.True(t, common.EmptyHash(b.m.lockedHash))

		// A's ROUND CHANGEs are lost; B, C and D time out.
		s.drop(bft.MsgRoundChange, []int{0}, s.all())
		s.timeout(1, 2, 3)

		// B re-proposed X with a justification proving X@0.
		pp := s.sentPreprepare(1, viewAt(1, 1))
		require.NotNil(t, pp)
		require.Equal(t, x.Hash(), pp.Proposal.Hash())
		require.GreaterOrEqual(t, len(pp.RoundChangeCertificate), 3)
		require.GreaterOrEqual(t, len(pp.PreparedMessages), 3)
		claims := 0
		for _, msg := range pp.RoundChangeCertificate {
			require.Empty(t, msg.Evidence, "embedded ROUND CHANGEs are stripped")
			var rc *bft.RoundChange
			require.NoError(t, msg.Decode(&rc))
			if rc.Prepared != nil {
				require.Equal(t, x.Hash(), rc.Prepared.Digest)
				require.Equal(t, int64(0), rc.Prepared.Round.Int64())
				claims++
			}
		}
		require.Equal(t, 2, claims, "C and D claim X@0")
		for _, id := range []int{1, 2, 3} {
			require.Equal(t, x.Hash(), s.nodes[id].requireCommitted(1, 1).Hash())
		}
	})
}

// A locked node gets a certificate of the new round before its COMMIT, and B, which
// adopted X@0 from the justification, moves to X@1 as well.
func TestRecoverySplitLockReproposalRefreshesPreparedCertificate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newRecoveryNet(t, 4, permissionlessConfig())
		x := splitLock(t, s)
		s.drop(bft.MsgRoundChange, []int{0}, s.all())
		// Withhold every round-1 COMMIT so the evidence is inspected before height 1 is decided.
		s.drop(bft.MsgCommit, s.all(), s.all(), 1)
		s.timeout(1, 2, 3)
		for _, id := range []int{1, 2, 3} {
			n := s.nodes[id]
			n.requireUncommitted(1)
			require.Equal(t, statePrepared, n.m.state)
			cert := n.m.preparedCertificate
			require.NotNil(t, cert, "node %d", id)
			require.Equal(t, int64(1), cert.View.Round.Int64(), "node %d", id)
			require.Equal(t, x.Hash(), cert.Proposal.Hash())
			require.NoError(t, s.nodes[0].m.verifyPreparedCertificate(cert, viewAt(1, 2)))
		}
	})
}

// A node locked on X@0 adopts another value Y that is proven prepared at a higher
// round, and PREPAREs it, so that the committee can finish on Y. The node can also
// be the one that has to propose Y.
func TestRecoveryJustifiedPreprepareOverridesOlderLock(t *testing.T) {
	for _, tc := range []struct {
		name   string
		behind int // the node locked on X@0
		others []int
	}{
		{"receiver", 3, []int{0, 1, 2}},
		{"proposer", 2, []int{0, 1, 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newRecoveryNet(t, 4, permissionlessConfig())
				behind := s.nodes[tc.behind]

				// Round 0: only one node reaches the PREPARE quorum for X, and its
				// COMMIT is lost.
				s.dropPeers(bft.MsgPrepare, s.all(), tc.others, 0)
				s.drop(bft.MsgCommit, []int{tc.behind}, s.all(), 0)
				s.advance(1)
				x := s.sentPreprepare(0, viewAt(1, 0)).Proposal
				require.Equal(t, x.Hash(), behind.m.lockedHash)
				for _, id := range tc.others {
					require.False(t, s.nodes[id].m.isHashLocked())
				}

				// Round 1: B does not hear the claim and proposes its own block Y,
				// which the node never sees. The others lock Y@1.
				s.drop(bft.MsgRoundChange, []int{tc.behind}, []int{1}, 1)
				s.drop(bft.MsgPreprepare, []int{1}, []int{tc.behind}, 1)
				s.drop(bft.MsgCommit, tc.others, s.all(), 1)
				s.timeout(s.all()...)
				y := s.sentPreprepare(1, viewAt(1, 1)).Proposal
				require.NotEqual(t, x.Hash(), y.Hash())
				for _, id := range tc.others {
					require.Equal(t, y.Hash(), s.nodes[id].m.lockedHash)
					require.Equal(t, int64(1), s.nodes[id].m.preparedCertificate.View.Round.Int64())
				}
				require.Equal(t, x.Hash(), behind.m.lockedHash)
				require.Zero(t, behind.m.preparedCertificate.View.Round.Sign())

				// Round 2: C proposes Y again with the certificate of round 1.
				s.hold(tc.behind, 2)
				s.timeout(s.all()...)
				require.Equal(t, y.Hash(), s.sentPreprepare(2, viewAt(1, 2)).Proposal.Hash())
				require.Equal(t, statePreprepared, behind.m.state)
				require.Equal(t, y.Hash(), behind.m.lockedHash)
				require.Equal(t, int64(1), behind.m.preparedCertificate.View.Round.Int64())

				s.release()
				for _, n := range s.nodes {
					require.Equal(t, y.Hash(), n.requireCommitted(1, 2).Hash())
				}
			})
		})
	}
}

// A node locked on Y@1 whose ROUND CHANGE was lost receives X, justified only by
// an older X@0 certificate. Y was never decided, or the quorum would carry its
// claim, so the node PREPAREs X. Its lock stays Y@1 until the PREPARE quorum for X
// replaces it.
func TestRecoveryJustifiedPreprepareAcceptedDespiteNewerLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newRecoveryNet(t, 4, permissionlessConfig())
		a, d := s.nodes[0], s.nodes[3]

		// Round 0: only A locks X.
		s.dropPeers(bft.MsgPrepare, s.all(), []int{1, 2, 3}, 0)
		s.drop(bft.MsgCommit, []int{0}, s.all(), 0)
		s.advance(1)
		x := s.sentPreprepare(0, viewAt(1, 0)).Proposal
		require.Equal(t, x.Hash(), a.m.lockedHash)

		// Round 1: B does not hear A's claim and proposes Y. Only D locks Y@1,
		// while A PREPAREs Y but keeps X@0 without a quorum.
		s.drop(bft.MsgRoundChange, []int{0}, []int{1}, 1)
		s.dropPeers(bft.MsgPrepare, s.all(), []int{0, 1, 2}, 1)
		s.drop(bft.MsgCommit, []int{3}, s.all(), 1)
		s.timeout(s.all()...)
		y := s.sentPreprepare(1, viewAt(1, 1)).Proposal
		require.NotEqual(t, x.Hash(), y.Hash())
		require.Equal(t, y.Hash(), d.m.lockedHash)
		require.Equal(t, int64(1), d.m.preparedCertificate.View.Round.Int64())
		require.Equal(t, x.Hash(), a.m.lockedHash)
		require.Zero(t, a.m.preparedCertificate.View.Round.Sign())

		// Round 2: C's quorum {A, B, C} carries only A's claim, so C proposes X.
		s.drop(bft.MsgRoundChange, []int{3}, []int{2}, 2)
		s.hold(3, 2)
		s.timeout(s.all()...)
		require.Equal(t, x.Hash(), s.sentPreprepare(2, viewAt(1, 2)).Proposal.Hash())
		require.Equal(t, int64(2), d.m.round.Int64())
		require.False(t, d.m.waitingForRoundChange)
		require.Equal(t, statePreprepared, d.m.state)
		require.Equal(t, x.Hash(), d.m.preprepare.Proposal.Hash())
		require.Equal(t, y.Hash(), d.m.lockedHash, "kept until a PREPARE quorum replaces it")
		require.Equal(t, int64(1), d.m.preparedCertificate.View.Round.Int64())

		s.release()
		for _, n := range s.nodes {
			require.Equal(t, x.Hash(), n.requireCommitted(1, 2).Hash())
		}
	})
}

// A certificate in which a COMMIT counts toward the prepared quorum works end to
// end: a peer admits the ROUND CHANGE that carries it, a seal for another round is
// refused, and the PRE-PREPARE of the next round carries the COMMIT.
func TestRecoveryRoundChangeCarriesCommitVoteCertificate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newRecoveryNet(t, 4, permissionlessConfig())
		a, b, c, d := s.nodes[0], s.nodes[1], s.nodes[2], s.nodes[3]

		// Round 0: nobody reaches a PREPARE quorum. D holds the PREPAREs of C and of
		// itself, and then a COMMIT of A completes its lock. D's COMMIT is lost, so D
		// is the only one with a claim.
		s.dropPeers(bft.MsgPrepare, s.all(), []int{0, 1, 2}, 0)
		s.drop(bft.MsgPrepare, []int{0, 1}, []int{3}, 0)
		s.drop(bft.MsgCommit, []int{3}, s.all(), 0)
		s.advance(1)
		x := s.sentPreprepare(0, viewAt(1, 0)).Proposal
		require.False(t, d.m.isHashLocked())
		commit := &bft.Subject{View: viewAt(1, 0), Digest: x.Hash(), PrevHash: x.ParentHash()}
		require.NoError(t, d.m.handleMsg(a.m.signPayload(&wireMessage{Hash: x.ParentHash(), Code: bft.MsgCommit, Msg: mustEncode(t, commit)})))
		require.Equal(t, x.Hash(), d.m.lockedHash)
		cert := d.m.preparedCertificate
		isCommit := func(m *bft.Message) bool { return m.Code == bft.MsgCommit && m.Address == a.b.address }
		at := slices.IndexFunc(cert.Messages, isCommit)
		require.NotEqual(t, -1, at)

		// A seal of A for another round does not count.
		forged := *cert
		forged.Messages = slices.Clone(cert.Messages)
		forged.Messages[at] = a.signVote(bft.MsgCommit, viewAt(1, 0), x.(*types.Block))
		var vote bft.Commit
		require.NoError(t, forged.Messages[at].Decode(&vote))
		vote.CommittedSeal = sealOver(t, a.b.privateKey, istanbul.PrepareCommittedSealWithRound(x.Hash(), 1))
		forged.Messages[at].Msg = mustEncode(t, &vote)
		unsigned, err := forged.Messages[at].PayloadNoSig()
		require.NoError(t, err)
		forged.Messages[at].Signature = sealOver(t, a.b.privateKey, unsigned)
		claim, evidence := claimFor(t, &forged)
		require.ErrorIs(t, b.m.handleMsg(d.signRoundChange(viewAt(1, 1), x.ParentHash(), claim, evidence)), bft.ErrInvalidMessage)

		// The genuine certificate is admitted.
		claim, evidence = claimFor(t, cert)
		require.ErrorIs(t, c.m.handleMsg(d.signRoundChange(viewAt(1, 1), x.ParentHash(), claim, evidence)), errIgnored)
		require.Equal(t, 1, c.m.roundChangeSets[1].Size())

		// Round 1: B's quorum {B, C, D} carries D's claim, so B proposes X again.
		s.drop(bft.MsgRoundChange, []int{0}, []int{1}, 1)
		s.timeout(s.all()...)
		pp := s.sentPreprepare(1, viewAt(1, 1))
		require.Equal(t, x.Hash(), pp.Proposal.Hash())
		require.True(t, slices.ContainsFunc(pp.PreparedMessages, isCommit))
		for _, n := range s.nodes {
			require.Equal(t, x.Hash(), n.requireCommitted(1, 1).Hash())
		}
	})
}

// A quorum locks X at round 0 without committing. Before the fork the round-1
// proposer re-proposes its hash lock and the ROUND CHANGEs stay in the legacy
// form; after it the proposer re-proposes through the certificates its ROUND
// CHANGE quorum claims. Both commit X at round 1.
func TestRecoveryLockedProposalPreAndPostFork(t *testing.T) {
	for _, tc := range []struct {
		name           string
		cfg            *params.ChainConfig
		permissionless bool
	}{
		{"legacy", legacyConfig(), false},
		{"permissionless", permissionlessConfig(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newRecoveryNet(t, 4, tc.cfg)
				s.drop(bft.MsgCommit, s.all(), s.all(), 0)
				s.advance(1)
				x := s.nodes[0].m.preprepare.Proposal
				for _, n := range s.nodes {
					n.requireUncommitted(1)
					require.Equal(t, x.Hash(), n.m.lockedHash)
					require.Equal(t, tc.permissionless, n.m.preparedCertificate != nil)
				}
				s.timeout(0, 1, 2, 3)
				rcs := s.sentRoundChanges()
				require.Len(t, rcs, 4)
				for _, msg := range rcs {
					var rc *bft.RoundChange
					require.NoError(t, msg.Decode(&rc))
					if tc.permissionless {
						require.NotNil(t, rc.Prepared, "every locked node claims its lock")
						require.Equal(t, x.Hash(), rc.Prepared.Digest)
						require.NotEmpty(t, msg.Evidence)
					} else {
						require.Nil(t, rc.Prepared)
						require.Empty(t, msg.Evidence)
					}
				}
				for _, n := range s.nodes {
					require.Equal(t, x.Hash(), n.requireCommitted(1, 1).Hash())
				}
			})
		})
	}
}

// Across the fork boundary: height 1 is legacy and height 2 permissionless.
// The recovery round at height 2 carries prepared claims and commits with
// round-bound seals; height 1 is untouched.
func TestRecoveryForkBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := &params.ChainConfig{PermissionlessCompatibleBlock: big.NewInt(2)}
		s := newRecoveryNet(t, 4, cfg)
		s.advance(1)
		for _, n := range s.nodes {
			n.requireCommitted(1, 0)
			require.Equal(t, uint64(2), n.m.sequence.Uint64())
		}
		s.drop(bft.MsgCommit, s.all(), s.all(), 0)
		s.advance(2)
		for _, n := range s.nodes {
			n.requireUncommitted(2)
			require.NotNil(t, n.m.preparedCertificate)
		}
		s.timeout(0, 1, 2, 3)
		for _, n := range s.nodes {
			n.requireCommitted(2, 1)
		}
	})
}

// Round 0 commits without recovery state, before and after the Permissionless fork.
func TestRoundZeroNeedsNoRecovery(t *testing.T) {
	for _, cfg := range []*params.ChainConfig{legacyConfig(), permissionlessConfig()} {
		synctest.Test(t, func(t *testing.T) {
			s := newRecoveryNet(t, 4, cfg)
			s.advance(1)
			for _, n := range s.nodes {
				n.requireCommitted(1, 0)
				require.Nil(t, n.m.roundChangeCertificate)
			}
			s.advance(2)
			for _, n := range s.nodes {
				n.requireCommitted(2, 0)
			}
		})
	}
}

// ROUND CHANGE admission: Evidence must be bound to a signed claim and prove
// it. Every rejection leaves the sender out of the round-change set.
func TestRecoveryRoundChangeEvidenceValidation(t *testing.T) {
	type mutate func(t *testing.T, s *recoveryNet, cert *bft.PreparedCertificate) []byte
	resign := func(t *testing.T, s *recoveryNet, cert *bft.PreparedCertificate) []byte {
		claim, evidence := claimFor(t, cert)
		return s.nodes[2].signRoundChange(viewAt(1, 1), s.nodes[2].m.parentHash, claim, evidence)
	}
	for _, tc := range []struct {
		name string
		make mutate
		want error
	}{
		{"accepts the genuine certificate", func(t *testing.T, s *recoveryNet, cert *bft.PreparedCertificate) []byte {
			return resign(t, s, cert)
		}, nil},
		{"evidence other than the signed hash", func(t *testing.T, s *recoveryNet, cert *bft.PreparedCertificate) []byte {
			claim, _ := claimFor(t, cert)
			other := *cert
			other.Messages = cert.Messages[:len(cert.Messages)-1]
			return s.nodes[2].signRoundChange(viewAt(1, 1), s.nodes[2].m.parentHash, claim, mustEncode(t, &other))
		}, bft.ErrInvalidMessage},
		{"evidence without a claim", func(t *testing.T, s *recoveryNet, cert *bft.PreparedCertificate) []byte {
			return s.nodes[2].signRoundChange(viewAt(1, 1), s.nodes[2].m.parentHash, nil, mustEncode(t, cert))
		}, bft.ErrInvalidMessage},
		{"claim without evidence", func(t *testing.T, s *recoveryNet, cert *bft.PreparedCertificate) []byte {
			claim, _ := claimFor(t, cert)
			return s.nodes[2].signRoundChange(viewAt(1, 1), s.nodes[2].m.parentHash, claim, nil)
		}, bft.ErrInvalidMessage},
		{"claim of another digest", func(t *testing.T, s *recoveryNet, cert *bft.PreparedCertificate) []byte {
			claim, evidence := claimFor(t, cert)
			claim.Digest = common.Hash{1}
			return s.nodes[2].signRoundChange(viewAt(1, 1), s.nodes[2].m.parentHash, claim, evidence)
		}, bft.ErrInvalidMessage},
		{"claim at the round-change round", func(t *testing.T, s *recoveryNet, cert *bft.PreparedCertificate) []byte {
			claim, evidence := claimFor(t, cert)
			claim.Round = big.NewInt(1)
			return s.nodes[2].signRoundChange(viewAt(1, 1), s.nodes[2].m.parentHash, claim, evidence)
		}, bft.ErrInvalidMessage},
		{"votes below quorum", func(t *testing.T, s *recoveryNet, cert *bft.PreparedCertificate) []byte {
			short := *cert
			short.Messages = cert.Messages[:2]
			return resign(t, s, &short)
		}, bft.ErrInvalidMessage},
		{"duplicate voter", func(t *testing.T, s *recoveryNet, cert *bft.PreparedCertificate) []byte {
			dup := *cert
			dup.Messages = []*bft.Message{cert.Messages[0], cert.Messages[0], cert.Messages[1]}
			return resign(t, s, &dup)
		}, bft.ErrInvalidMessage},
		{"forged vote signature", func(t *testing.T, s *recoveryNet, cert *bft.PreparedCertificate) []byte {
			forged := *cert
			forged.Messages = append([]*bft.Message(nil), cert.Messages...)
			vote := *forged.Messages[0]
			vote.Signature = forged.Messages[1].Signature
			forged.Messages[0] = &vote
			return resign(t, s, &forged)
		}, bft.ErrInvalidMessage},
		{"proposal padded with committed seals", func(t *testing.T, s *recoveryNet, cert *bft.PreparedCertificate) []byte {
			header := cert.Proposal.Header()
			require.NoError(t, s.nodes[0].b.sealer.WriteCommittedSeals(header, [][]byte{make([]byte, 65)}))
			padded := *cert
			padded.Proposal = cert.Proposal.WithSeal(header)
			require.Equal(t, cert.Proposal.Hash(), padded.Proposal.Hash(), "the block hash excludes committed seals")
			return resign(t, s, &padded)
		}, bft.ErrInvalidMessage},
		{"transactions of another block", func(t *testing.T, s *recoveryNet, cert *bft.PreparedCertificate) []byte {
			tx := types.NewTransaction(0, common.Address{1}, common.Big0, params.TxGas, common.Big1, nil)
			tx, err := types.SignTx(tx, types.LatestSignerForChainID(common.Big1), s.nodes[0].b.privateKey)
			require.NoError(t, err)
			other := *cert
			other.Proposal = types.NewBlockWithHeader(cert.Proposal.Header()).WithBody([]*types.Transaction{tx})
			require.Equal(t, cert.Proposal.Hash(), other.Proposal.Hash(), "the votes name only the header")
			return resign(t, s, &other)
		}, bft.ErrInvalidMessage},
		{"another parent", func(t *testing.T, s *recoveryNet, cert *bft.PreparedCertificate) []byte {
			claim, evidence := claimFor(t, cert)
			return s.nodes[2].signRoundChange(viewAt(1, 1), common.Hash{0xba, 0xd}, claim, evidence)
		}, errInconsistentSubject},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newRecoveryNet(t, 4, permissionlessConfig())
				splitLock(t, s)
				cert := s.nodes[2].m.preparedCertificate
				require.NotNil(t, cert)
				b := s.nodes[1]
				payload := tc.make(t, s, cert)
				err := b.m.handleMsg(payload)
				if tc.want == nil {
					// A retained ROUND CHANGE for a round above the current one
					// without a quorum reports errIgnored.
					require.ErrorIs(t, err, errIgnored)
					require.NotNil(t, b.m.roundChangeSets[1].Get(s.addrs[2]))
					key, kerr := preparedKey(big.NewInt(1), &bft.PreparedClaim{Round: big.NewInt(0), Digest: cert.Proposal.Hash()})
					require.NoError(t, kerr)
					require.NotNil(t, b.m.preparedCertificates[key], "a verified certificate is cached by claim")
					require.Nil(t, b.m.roundChangeSets[1].Get(s.addrs[2]).Evidence, "only the stripped envelope is retained")
					return
				}
				require.ErrorIs(t, err, tc.want)
				if set := b.m.roundChangeSets[1]; set != nil {
					require.Nil(t, set.Get(s.addrs[2]))
				}
			})
		})
	}
}

// Each vote of a prepared certificate must be a vote of a committee member for that
// block in that view. In every case one vote is wrong and would complete the quorum.
func TestPreparedCertificateVotes(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(s *recoveryNet, cert *bft.PreparedCertificate, sub *bft.Subject)
		ok   bool
	}{
		{"three members", func(*recoveryNet, *bft.PreparedCertificate, *bft.Subject) {}, true},
		{"another round", func(_ *recoveryNet, _ *bft.PreparedCertificate, sub *bft.Subject) { sub.View = viewAt(1, 1) }, false},
		{"another height", func(_ *recoveryNet, _ *bft.PreparedCertificate, sub *bft.Subject) { sub.View = viewAt(2, 0) }, false},
		{"another block", func(_ *recoveryNet, _ *bft.PreparedCertificate, sub *bft.Subject) { sub.Digest = common.Hash{1} }, false},
		{"another parent", func(_ *recoveryNet, _ *bft.PreparedCertificate, sub *bft.Subject) { sub.PrevHash = common.Hash{1} }, false},
		{"not in the committee", func(s *recoveryNet, _ *bft.PreparedCertificate, _ *bft.Subject) { s.committees[0] = s.addrs[1:] }, false},
	} {
		for _, code := range []uint64{bft.MsgPrepare, bft.MsgCommit} {
			t.Run(fmt.Sprintf("%s/code=%d", tc.name, code), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s := newRecoveryNet(t, 4, permissionlessConfig())
					x := s.nodes[0].proposal(1)
					cert := &bft.PreparedCertificate{View: viewAt(1, 0), Proposal: x}
					sub := &bft.Subject{View: viewAt(1, 0), Digest: x.Hash(), PrevHash: x.ParentHash()}
					tc.edit(s, cert, sub)
					cert.Messages = []*bft.Message{
						s.nodes[0].signSubject(code, sub),
						s.nodes[1].signVote(bft.MsgPrepare, viewAt(1, 0), x),
						s.nodes[2].signVote(bft.MsgCommit, viewAt(1, 0), x),
					}
					err := s.nodes[3].m.verifyPreparedCertificate(cert, viewAt(1, 1))
					require.Equal(t, tc.ok, err == nil, "%v", err)
				})
			})
		}
	}
}

// A certificate proves a block of the height of the ROUND CHANGE, prepared in an
// earlier round.
func TestPreparedCertificateView(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newRecoveryNet(t, 4, permissionlessConfig())
		x, judge := s.nodes[0].proposal(1), s.nodes[3].m
		certificate := func(view *bft.View) *bft.PreparedCertificate {
			cert := &bft.PreparedCertificate{View: view, Proposal: x}
			for _, n := range s.nodes[:3] {
				cert.Messages = append(cert.Messages, n.signVote(bft.MsgPrepare, view, x))
			}
			return cert
		}
		require.NoError(t, judge.verifyPreparedCertificate(certificate(viewAt(1, 0)), viewAt(1, 1)))
		require.Error(t, judge.verifyPreparedCertificate(certificate(viewAt(1, 1)), viewAt(1, 1)), "same round")
		require.Error(t, judge.verifyPreparedCertificate(certificate(viewAt(1, 0)), viewAt(2, 1)), "earlier height")
		require.Error(t, judge.verifyPreparedCertificate(certificate(viewAt(2, 0)), viewAt(2, 1)), "block of another height")

		// The claim is checked too if its certificate has been verified before.
		claim, evidence := claimFor(t, certificate(viewAt(1, 0)))
		msg := &wireMessage{Code: bft.MsgRoundChange, Prepared: claim, Evidence: evidence}
		_, err := judge.verifyRoundChangeEvidence(msg, viewAt(1, 1))
		require.NoError(t, err)
		_, err = judge.verifyRoundChangeEvidence(msg, viewAt(1, 0))
		require.Error(t, err)

		// Other evidence for the same claim is verified on its own.
		short := certificate(viewAt(1, 0))
		short.Messages = short.Messages[:2]
		for name, other := range map[string][]byte{"fewer votes": mustEncode(t, short), "trailing byte": append(slices.Clone(evidence), 0)} {
			otherClaim := &bft.PreparedClaim{Round: claim.Round, Digest: claim.Digest, EvidenceHash: crypto.Keccak256Hash(other)}
			_, err = judge.verifyRoundChangeEvidence(&wireMessage{Code: bft.MsgRoundChange, Prepared: otherClaim, Evidence: other}, viewAt(1, 1))
			require.Error(t, err, name)
		}
	})
}

// A certificate is refused if one of its messages cannot be used, even if the others
// are a quorum.
func TestCertificateWithUnusableMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newRecoveryNet(t, 4, permissionlessConfig())
		x, judge, target := s.nodes[0].proposal(1), s.nodes[3].m, viewAt(1, 1)
		cert := &bft.PreparedCertificate{View: viewAt(1, 0), Proposal: x}
		var roundChanges []*bft.Message
		for _, n := range s.nodes[:3] {
			cert.Messages = append(cert.Messages, n.signVote(bft.MsgPrepare, cert.View, x))
			roundChange := new(bft.Message)
			require.NoError(t, roundChange.FromPayload(n.signRoundChange(target, judge.parentHash, nil, nil), nil))
			roundChanges = append(roundChanges, roundChange)
		}
		undecodable := func(message *bft.Message) *bft.Message {
			bad := *message
			bad.Msg, bad.Address = []byte{1}, s.addrs[3]
			unsigned, err := bad.PayloadNoSig()
			require.NoError(t, err)
			bad.Signature, err = s.nodes[3].b.sign(unsigned)
			require.NoError(t, err)
			return &bad
		}

		votes := cert.Messages
		require.NoError(t, judge.verifyPreparedCertificateVotes(cert))
		commit := s.nodes[0].signVote(bft.MsgCommit, cert.View, x)
		for name, extra := range map[string]*bft.Message{
			"second vote of a member": commit, "undecodable PREPARE": undecodable(votes[0]), "undecodable COMMIT": undecodable(commit),
		} {
			cert.Messages = append(slices.Clone(votes), extra)
			require.Error(t, judge.verifyPreparedCertificateVotes(cert), name)
		}

		_, _, err := judge.verifyRoundChangeCertificate(roundChanges, target)
		require.NoError(t, err)
		for name, extra := range map[string]*bft.Message{
			"second message of a member": roundChanges[0], "undecodable ROUND CHANGE": undecodable(roundChanges[0]),
		} {
			_, _, err = judge.verifyRoundChangeCertificate(append(slices.Clone(roundChanges), extra), target)
			require.Error(t, err, name)
		}
	})
}

// Each ROUND CHANGE that justifies a proposal must be signed by a committee member
// for that view and parent. In every case one message is wrong and would complete
// the quorum.
func TestRoundChangeCertificateMessages(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(s *recoveryNet, view *bft.View, parent *common.Hash, claim *bft.PreparedClaim)
		ok   bool
	}{
		{"three members", func(*recoveryNet, *bft.View, *common.Hash, *bft.PreparedClaim) {}, true},
		{"another round", func(_ *recoveryNet, view *bft.View, _ *common.Hash, _ *bft.PreparedClaim) { view.Round = common.Big3 }, false},
		{"another height", func(_ *recoveryNet, view *bft.View, _ *common.Hash, _ *bft.PreparedClaim) {
			view.Sequence = common.Big2
		}, false},
		{"another parent", func(_ *recoveryNet, _ *bft.View, parent *common.Hash, _ *bft.PreparedClaim) { *parent = common.Hash{1} }, false},
		{"not in the committee", func(s *recoveryNet, _ *bft.View, _ *common.Hash, _ *bft.PreparedClaim) { s.committees[2] = s.addrs[1:] }, false},
		{"claim of the same round", func(_ *recoveryNet, _ *bft.View, _ *common.Hash, claim *bft.PreparedClaim) { claim.Round = common.Big2 }, false},
		{"claim without a block", func(_ *recoveryNet, _ *bft.View, _ *common.Hash, claim *bft.PreparedClaim) {
			claim.Digest = common.Hash{}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newRecoveryNet(t, 4, permissionlessConfig())
				judge := s.nodes[3].m
				view, parent := viewAt(1, 2), judge.parentHash
				claim := &bft.PreparedClaim{Round: common.Big1, Digest: common.Hash{2}, EvidenceHash: common.Hash{3}}
				tc.edit(s, view, &parent, claim)
				certificate := make([]*bft.Message, 3)
				for i, payload := range [][]byte{
					s.nodes[0].signRoundChange(view, parent, claim, nil),
					s.nodes[1].signRoundChange(viewAt(1, 2), judge.parentHash, nil, nil),
					s.nodes[2].signRoundChange(viewAt(1, 2), judge.parentHash, nil, nil),
				} {
					certificate[i] = new(bft.Message)
					require.NoError(t, certificate[i].FromPayload(payload, nil))
				}
				highest, _, err := judge.verifyRoundChangeCertificate(certificate, viewAt(1, 2))
				require.Equal(t, tc.ok, err == nil, "%v", err)
				if tc.ok {
					require.Equal(t, common.Big1, highest)
					certificate[0].Signature = certificate[1].Signature
					_, _, err = judge.verifyRoundChangeCertificate(certificate, viewAt(1, 2))
					require.Error(t, err, "signed by another member")
				}
			})
		})
	}
}

// A claim or Evidence cannot enter a legacy height, through the codec or the
// machine.
func TestRecoveryRoundChangeRejectsEvidenceBeforeFork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newRecoveryNet(t, 4, legacyConfig())
		claim := &bft.PreparedClaim{Round: big.NewInt(0), Digest: common.Hash{1}, EvidenceHash: crypto.Keccak256Hash([]byte{1})}
		msg := &wireMessage{
			Hash: s.nodes[2].m.parentHash, Code: bft.MsgRoundChange,
			Msg: mustEncode(t, &bft.Subject{View: viewAt(1, 1), PrevHash: s.nodes[2].m.parentHash}), Prepared: claim, Evidence: []byte{1},
		}
		require.Nil(t, s.nodes[2].m.signPayload(msg), "the legacy codec cannot carry a claim")
		msg.Address = s.addrs[2]
		require.ErrorIs(t, s.nodes[1].m.handleRoundChange(msg, s.addrs[2]), bft.ErrInvalidMessage)
	})
}

// A ROUND CHANGE in a non-canonical encoding would be relayed, or embedded in a
// justification, with bytes its sender never signed.
func TestRecoveryRejectsNonCanonicalRoundChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newRecoveryNet(t, 4, permissionlessConfig())
		c := s.nodes[2]
		// RoundChange{View, Prepared: nil} with the optional claim written as an
		// explicit empty list, which decodes to the same value.
		view := mustEncode(t, viewAt(1, 1))
		inner, err := rlp.EncodeToBytes([]rlp.RawValue{view, {0xc0}})
		require.NoError(t, err)
		var decoded bft.RoundChange
		require.NoError(t, rlp.DecodeBytes(inner, &decoded))
		require.Nil(t, decoded.Prepared)
		msg := &bft.Message{PrevHash: c.m.parentHash, Code: bft.MsgRoundChange, Msg: inner, Address: c.b.address}
		unsigned, err := msg.PayloadNoSig()
		require.NoError(t, err)
		msg.Signature, err = c.b.sign(unsigned)
		require.NoError(t, err)
		payload, err := msg.Payload()
		require.NoError(t, err)
		var local wireMessage
		require.ErrorIs(t, local.FromPayloadForFork(payload, s.isPermissionlessAt, bft.GetSignatureAddress), errNonCanonicalMessage)
	})
}

// recoveryRound puts B, C and D in round 1 with B's justified PRE-PREPARE
// withheld from C and D, and returns X and B's justification.
func recoveryRound(t *testing.T, s *recoveryNet) (x *types.Block, rcc []*bft.Message, votes []*bft.Message) {
	x = splitLock(t, s)
	s.drop(bft.MsgRoundChange, []int{0}, s.all())
	s.drop(bft.MsgPreprepare, []int{1}, []int{0, 2, 3}, 1)
	s.timeout(1, 2, 3)
	b := s.nodes[1]
	require.Equal(t, int64(1), b.m.round.Int64())
	require.NotNil(t, b.m.preprepare)
	for _, id := range []int{2, 3} {
		n := s.nodes[id]
		require.Equal(t, int64(1), n.m.round.Int64())
		require.Equal(t, stateAcceptRequest, n.m.state)
		require.False(t, n.m.waitingForRoundChange)
	}
	return x, b.m.preprepare.RoundChangeCertificate, b.m.preprepare.PreparedMessages
}

// PRE-PREPARE justification: a locked receiver accepts only the value of the
// highest claim with its proof; an unjustified or malformed proposal starts the
// next round.
func TestRecoveryPreprepareJustification(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func(t *testing.T, s *recoveryNet, x *types.Block, rcc, votes []*bft.Message) *bft.Preprepare
		ok   bool
	}{
		{"justified re-proposal", func(t *testing.T, s *recoveryNet, x *types.Block, rcc, votes []*bft.Message) *bft.Preprepare {
			return &bft.Preprepare{View: viewAt(1, 1), Proposal: x, RoundChangeCertificate: rcc, PreparedMessages: votes}
		}, true},
		{"no justification", func(t *testing.T, s *recoveryNet, x *types.Block, rcc, votes []*bft.Message) *bft.Preprepare {
			return &bft.Preprepare{View: viewAt(1, 1), Proposal: x}
		}, false},
		{"round-change quorum below quorum", func(t *testing.T, s *recoveryNet, x *types.Block, rcc, votes []*bft.Message) *bft.Preprepare {
			return &bft.Preprepare{View: viewAt(1, 1), Proposal: x, RoundChangeCertificate: rcc[:2], PreparedMessages: votes}
		}, false},
		{"round-change message with evidence", func(t *testing.T, s *recoveryNet, x *types.Block, rcc, votes []*bft.Message) *bft.Preprepare {
			with := append([]*bft.Message(nil), rcc...)
			m := *with[0]
			m.Evidence = []byte{1}
			with[0] = &m
			return &bft.Preprepare{View: viewAt(1, 1), Proposal: x, RoundChangeCertificate: with, PreparedMessages: votes}
		}, false},
		{"claimed value without its votes", func(t *testing.T, s *recoveryNet, x *types.Block, rcc, votes []*bft.Message) *bft.Preprepare {
			return &bft.Preprepare{View: viewAt(1, 1), Proposal: x, RoundChangeCertificate: rcc}
		}, false},
		{"fresh value below the claim", func(t *testing.T, s *recoveryNet, x *types.Block, rcc, votes []*bft.Message) *bft.Preprepare {
			return &bft.Preprepare{View: viewAt(1, 1), Proposal: s.nodes[1].proposal(3), RoundChangeCertificate: rcc}
		}, false},
		{"other value with the claim's votes", func(t *testing.T, s *recoveryNet, x *types.Block, rcc, votes []*bft.Message) *bft.Preprepare {
			return &bft.Preprepare{View: viewAt(1, 1), Proposal: s.nodes[1].proposal(3), RoundChangeCertificate: rcc, PreparedMessages: votes}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newRecoveryNet(t, 4, permissionlessConfig())
				x, rcc, votes := recoveryRound(t, s)
				require.GreaterOrEqual(t, len(rcc), 3)
				require.GreaterOrEqual(t, len(votes), 3)
				c := s.nodes[2]
				payload := s.nodes[1].signPreprepare(tc.make(t, s, x, rcc, votes))
				err := c.m.handleMsg(payload)
				if tc.ok {
					require.NoError(t, err)
					require.Equal(t, statePreprepared, c.m.state)
					return
				}
				require.ErrorIs(t, err, bft.ErrInvalidMessage)
				require.Equal(t, x.Hash(), c.m.lockedHash, "the lock survives a refused proposal")
				require.Equal(t, int64(2), c.m.round.Int64(), "a refused proposal starts the next round")
				require.True(t, c.m.waitingForRoundChange)
			})
		})
	}
}

// A node without a lock accepts a proposal below the highest claim. The nodes that
// locked the claimed block refuse it, so two blocks cannot both be decided.
func TestRecoveryUnlockedNodeAcceptsProposalBelowClaim(t *testing.T) {
	for _, withVotes := range []bool{false, true} {
		t.Run(fmt.Sprintf("votes=%v", withVotes), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newRecoveryNet(t, 4, permissionlessConfig())
				_, rcc, votes := recoveryRound(t, s)
				m, other := s.nodes[2].m, s.nodes[1].proposal(3)
				m.unlockHash()
				pp := &bft.Preprepare{View: viewAt(1, 1), Proposal: other, RoundChangeCertificate: rcc}
				if withVotes {
					pp.PreparedMessages = votes
				}
				require.NoError(t, m.handleMsg(s.nodes[1].signPreprepare(pp)))
				require.Equal(t, statePreprepared, m.state)
				require.Equal(t, other.Hash(), m.preprepare.Proposal.Hash())
			})
		})
	}
}

// Votes in a PRE-PREPARE prove the claim of its ROUND CHANGEs, so without a claim
// there are none.
func TestRecoveryVotesNeedClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newRecoveryNet(t, 4, permissionlessConfig())
		x, target := s.nodes[1].proposal(1), viewAt(1, 1)
		pp := &bft.Preprepare{View: target, Proposal: x}
		for _, n := range s.nodes[:3] {
			var msg bft.Message
			require.NoError(t, msg.FromPayload(n.signRoundChange(target, n.m.parentHash, nil, nil), nil))
			pp.RoundChangeCertificate = append(pp.RoundChangeCertificate, &msg)
		}
		judge := s.nodes[3].m
		_, err := judge.verifyPreprepareJustification(pp)
		require.NoError(t, err)
		pp.PreparedMessages = []*bft.Message{s.nodes[0].signVote(bft.MsgPrepare, viewAt(1, 0), x)}
		_, err = judge.verifyPreprepareJustification(pp)
		require.Error(t, err)
	})
}

// A block that arrives late is not proposed in place of the block that the ROUND
// CHANGEs prove.
func TestRecoveryLateRequestKeepsJustifiedValue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newRecoveryNet(t, 4, permissionlessConfig())
		x, _, _ := recoveryRound(t, s)
		b := s.nodes[1]
		b.m.proposedView, b.m.state = nil, stateAcceptRequest // as if its proposal had not been sent
		before := len(s.sent)
		s.enqueue(netDelivery{kind: deliverRequest, from: 1, to: 1, request: b.proposal(3)})
		s.drain()
		require.Len(t, s.sent, before)
		s.enqueue(netDelivery{kind: deliverRequest, from: 1, to: 1, request: x})
		s.drain()
		require.Greater(t, len(s.sent), before)
	})
}

// A PRE-PREPARE at round 0 carries no justification.
func TestRecoveryRoundZeroPreprepareRejectsJustification(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newRecoveryNet(t, 4, permissionlessConfig())
		a := s.nodes[0]
		x := a.proposal(1)
		rc := s.nodes[1].signRoundChange(viewAt(1, 1), s.nodes[1].m.parentHash, nil, nil)
		var embedded bft.Message
		require.NoError(t, embedded.FromPayload(rc, nil))
		payload := a.signPreprepare(&bft.Preprepare{View: viewAt(1, 0), Proposal: x, RoundChangeCertificate: []*bft.Message{&embedded}})
		require.ErrorIs(t, s.nodes[1].m.handleMsg(payload), bft.ErrInvalidMessage)
		require.Equal(t, int64(1), s.nodes[1].m.round.Int64())
	})
}

// A locked node that refuses a proposal below the highest claim first executes
// its lock once. A lock that fails execution is released, and the proposal is
// accepted as it would be by a node without a lock.
func TestRecoveryLockedNodeExecutesLockBeforeRefusing(t *testing.T) {
	for _, bad := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			s := newRecoveryNet(t, 4, permissionlessConfig())
			x, rcc, _ := recoveryRound(t, s)
			c := s.nodes[2]
			if bad {
				c.chain.badExec[x.Hash()] = true
			}
			fresh := &bft.Preprepare{View: viewAt(1, 1), Proposal: s.nodes[1].proposal(3), RoundChangeCertificate: rcc}
			err := c.m.handleMsg(s.nodes[1].signPreprepare(fresh))
			require.Equal(t, 1, c.executions)
			if bad {
				require.NoError(t, err)
				require.False(t, c.m.isHashLocked())
				require.Equal(t, statePreprepared, c.m.state)
				return
			}
			require.ErrorIs(t, err, bft.ErrInvalidMessage)
			require.True(t, c.m.isHashLocked())
		})
	}
}

// A confirmed execution failure releases the old certificate so the next
// round change can advertise the replacement, even if its round is lower.
func TestRecoveryRoundChangeClaimsReplacementCertificate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newRecoveryNet(t, 4, permissionlessConfig())
		n := s.nodes[2]
		valid := n.proposal(1)
		replacement := &bft.PreparedCertificate{View: viewAt(1, 0), Proposal: valid}
		for _, voter := range s.nodes[:3] {
			replacement.Messages = append(replacement.Messages, voter.signVote(bft.MsgPrepare, replacement.View, valid))
		}
		require.NoError(t, n.m.verifyPreparedCertificate(replacement, viewAt(1, 2)))

		n.m.catchUpRound(viewAt(1, 1))
		old := n.proposal(2)
		n.m.adoptPreparedCertificate(&bft.PreparedCertificate{View: viewAt(1, 1), Proposal: old})
		n.chain.badExec[old.Hash()] = true
		n.m.verifyLockedProposalExecution()
		require.True(t, n.chain.HasBadBlock(old.Hash()))
		require.Equal(t, common.Hash{}, n.m.lockedHash)
		require.Nil(t, n.m.preparedCertificate)
		n.m.adoptPreparedCertificate(replacement)

		n.m.sendRoundChange(big.NewInt(2))
		s.drain()
		for _, msg := range s.sentRoundChanges() {
			if msg.Address != n.b.address {
				continue
			}
			var rc bft.RoundChange
			require.NoError(t, msg.Decode(&rc))
			require.Equal(t, viewAt(1, 2), rc.View)
			require.NotNil(t, rc.Prepared)
			require.Equal(t, valid.Hash(), rc.Prepared.Digest)
			require.Equal(t, replacement.View.Round, rc.Prepared.Round)
			return
		}
		t.Fatal("missing round change from the recovering validator")
	})
}

// A lock that fails execution is released together with its prepared
// certificate, so that a certificate of the same round can be adopted. A
// failure to execute at all keeps both.
func TestRecoveryBadLockReleasesPreparedCertificate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newRecoveryNet(t, 4, permissionlessConfig())
		x, rcc, _ := recoveryRound(t, s)
		c := s.nodes[2]
		own := c.m.preparedCertificate
		require.NotNil(t, own)
		kept := *own // view, proposal and signed votes
		require.Equal(t, x.Hash(), own.Proposal.Hash())

		c.chain.executionError = errors.New("parent state temporarily unavailable")
		c.m.verifyLockedProposalExecution()
		require.NotNil(t, c.m.preparedCertificate, "a transient failure keeps the certificate")
		require.Equal(t, kept, *c.m.preparedCertificate, "a transient failure keeps the certificate with its votes")
		require.Equal(t, x.Hash(), c.m.lockedHash)
		c.chain.executionError = nil

		c.chain.badExec[x.Hash()] = true
		w := s.nodes[1].proposal(3)
		fresh := &bft.Preprepare{View: viewAt(1, 1), Proposal: w, RoundChangeCertificate: rcc}
		require.NoError(t, c.m.handleMsg(s.nodes[1].signPreprepare(fresh)))
		require.True(t, c.chain.HasBadBlock(x.Hash()))
		require.Nil(t, c.m.preparedCertificate, "the certificate goes with the bad lock")
		require.Equal(t, common.Hash{}, c.m.lockedHash)

		// A certificate at the round of the released one is now adopted.
		sameRound := &bft.PreparedCertificate{View: viewAt(1, own.View.Round.Int64()), Proposal: w}
		c.m.adoptPreparedCertificate(sameRound)
		require.Equal(t, sameRound, c.m.preparedCertificate, "the certificate of the same round is adopted")
		require.Equal(t, w.Hash(), c.m.lockedHash)
	})
}

// The highest claim wins: with X claimed at round 0 and Z at round 1 in the
// same quorum, only Z with Z@1 votes is justified.
func TestRecoveryHighestClaimSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newRecoveryNet(t, 4, permissionlessConfig())
		x, _, xVotes := recoveryRound(t, s)
		z := s.nodes[1].proposal(5)
		zView := viewAt(1, 1)
		var zVotes []*bft.Message
		for _, id := range []int{0, 1, 3} {
			zVotes = append(zVotes, s.nodes[id].signVote(bft.MsgPrepare, zView, z))
		}
		zCert := &bft.PreparedCertificate{View: zView, Proposal: z, Messages: zVotes}
		xCert := &bft.PreparedCertificate{View: viewAt(1, 0), Proposal: x, Messages: xVotes}
		target := viewAt(1, 2)
		parent := s.nodes[0].m.parentHash
		var rcc []*bft.Message
		for _, rc := range []struct {
			id   int
			cert *bft.PreparedCertificate
		}{{0, xCert}, {2, xCert}, {3, zCert}} {
			claim, _ := claimFor(t, rc.cert)
			var msg bft.Message
			require.NoError(t, msg.FromPayload(s.nodes[rc.id].signRoundChange(target, parent, claim, nil), nil))
			rcc = append(rcc, &msg)
		}
		judge := s.nodes[1].m // B has no lock, so call the check that does not depend on one
		highest, _, err := judge.verifyRoundChangeCertificate(rcc, target)
		require.NoError(t, err)
		require.Equal(t, int64(1), highest.Int64())
		highest, _, err = judge.verifyRoundChangeCertificate([]*bft.Message{rcc[2], rcc[0], rcc[1]}, target)
		require.NoError(t, err)
		require.Equal(t, int64(1), highest.Int64(), "the order of the messages does not matter")

		// A node that locked Z judges the proposal again if Z fails execution. X now has
		// the highest claim, and a node without a lock accepts another block too.
		for _, tc := range []struct {
			proposal *types.Block
			votes    []*bft.Message
			prepared bool
		}{{x, xVotes, true}, {s.nodes[1].proposal(7), nil, false}} {
			locked := s.nodes[2]
			delete(locked.chain.bad, z.Hash())
			locked.chain.badExec[z.Hash()] = true
			clear(locked.m.executedProposals)
			locked.m.adoptPreparedCertificate(zCert)
			require.Equal(t, z.Hash(), locked.m.lockedHash)
			prepared, err := locked.m.verifyRecoveryJustification(&bft.Preprepare{View: target, Proposal: tc.proposal, RoundChangeCertificate: rcc, PreparedMessages: tc.votes})
			require.NoError(t, err)
			require.False(t, locked.m.isHashLocked())
			require.Equal(t, tc.prepared, prepared != nil)
		}

		_, err = judge.verifyPreprepareJustification(&bft.Preprepare{View: target, Proposal: x, RoundChangeCertificate: rcc, PreparedMessages: xVotes})
		require.ErrorIs(t, err, errProposalNotHighestClaim)
		cert, err := judge.verifyPreprepareJustification(&bft.Preprepare{View: target, Proposal: z, RoundChangeCertificate: rcc, PreparedMessages: zVotes})
		require.NoError(t, err)
		require.Equal(t, z.Hash(), cert.Proposal.Hash())
		require.Equal(t, int64(1), cert.View.Round.Int64())

		// Adoption only moves forward.
		judge.adoptPreparedCertificate(cert)
		require.Equal(t, z.Hash(), judge.lockedHash)
		judge.adoptPreparedCertificate(xCert)
		require.Equal(t, z.Hash(), judge.lockedHash, "an older certificate never replaces a newer lock")

		// A proposer with a newer lock than every claim of its quorum proposes its
		// locked block again, justified by its own signed ROUND CHANGE.
		var xOnly []*bft.Message
		for _, id := range []int{0, 2, 3} {
			claim, _ := claimFor(t, xCert)
			var msg bft.Message
			require.NoError(t, msg.FromPayload(s.nodes[id].signRoundChange(target, parent, claim, nil), nil))
			xOnly = append(xOnly, &msg)
		}
		justification, prepared, err := judge.roundChangeJustification(xOnly, target)
		require.NoError(t, err)
		require.Equal(t, z.Hash(), prepared.Proposal.Hash())
		require.Len(t, justification, 4)
		var own *bft.RoundChange
		require.NoError(t, justification[3].Decode(&own))
		require.Equal(t, s.addrs[1], justification[3].Address)
		require.Equal(t, int64(1), own.Prepared.Round.Int64())
		_, err = judge.verifyPreprepareJustification(&bft.Preprepare{View: target, Proposal: z, RoundChangeCertificate: justification, PreparedMessages: prepared.Messages})
		require.NoError(t, err)
		// Its newer ROUND CHANGE replaces an older one of its own in the quorum.
		var older bft.Message
		claim, _ := claimFor(t, xCert)
		require.NoError(t, older.FromPayload(s.nodes[1].signRoundChange(target, parent, claim, nil), nil))
		justification, _, err = judge.roundChangeJustification([]*bft.Message{xOnly[0], &older, xOnly[2]}, target)
		require.NoError(t, err)
		require.Len(t, justification, 3)

		// An import can record the retained lock as bad after the round starts.
		judge.startNewRound(target.Round)
		require.True(t, judge.isHashLocked())
		s.nodes[1].chain.bad[z.Hash()] = true
		highest, _, err = judge.verifyRoundChangeCertificate(rcc, target)
		require.NoError(t, err)
		require.Equal(t, int64(0), highest.Int64(), "the void Z@1 claim no longer wins")
		pp := &bft.Preprepare{View: target, Proposal: x, RoundChangeCertificate: rcc, PreparedMessages: xVotes}
		require.NoError(t, judge.handleMsg(s.nodes[2].signPreprepare(pp)))
		require.Equal(t, statePreprepared, judge.state)
		// A timeout before a new prepare quorum must advertise X@0.
		before := len(s.sent)
		s.timeout(1)
		for _, payload := range s.sent[before:] {
			var msg bft.Message
			require.NoError(t, msg.FromPayloadForFork(payload, s.isPermissionlessAt, bft.GetSignatureAddress))
			if msg.Code != bft.MsgRoundChange || msg.Address != s.addrs[1] {
				continue
			}
			var rc bft.RoundChange
			require.NoError(t, msg.Decode(&rc))
			require.Equal(t, viewAt(1, 3), rc.View)
			require.NotNil(t, rc.Prepared)
			require.Equal(t, x.Hash(), rc.Prepared.Digest)
			require.Equal(t, xCert.View.Round, rc.Prepared.Round)
			return
		}
		t.Fatal("missing round change from the recovering validator")
	})
}

// A sender's ROUND CHANGE is replaced only by one with a strictly higher claim,
// so alternating signed variants cannot force re-verification.
func TestRecoveryRoundChangeReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newRecoveryNet(t, 4, permissionlessConfig())
		splitLock(t, s)
		b, c := s.nodes[1], s.nodes[2]
		retained := func() *wireMessage { return b.m.roundChangeSets[1].Get(c.b.address) }
		bare := c.signRoundChange(viewAt(1, 1), c.m.parentHash, nil, nil)
		// Round 1 is above B's round, so a retained message reports errIgnored.
		require.ErrorIs(t, b.m.handleMsg(bare), errIgnored)
		require.NotNil(t, retained())
		require.Nil(t, retained().Prepared)
		claim, evidence := claimFor(t, c.m.preparedCertificate)
		withClaim := c.signRoundChange(viewAt(1, 1), c.m.parentHash, claim, evidence)
		require.ErrorIs(t, b.m.handleMsg(withClaim), errIgnored)
		require.NotNil(t, retained().Prepared, "a claim replaces a bare ROUND CHANGE")
		verified := len(b.m.verifiedEvidence)
		require.ErrorIs(t, b.m.checkRoundChange(big.NewInt(1), retained()), errIgnored, "an identical copy is ignored")
		require.ErrorIs(t, b.m.handleMsg(bare), errIgnored)
		require.NotNil(t, retained().Prepared, "a bare ROUND CHANGE cannot replace a claim")
		require.ErrorIs(t, b.m.handleMsg(withClaim), errIgnored)
		require.Equal(t, verified, len(b.m.verifiedEvidence))
	})
}

// Future ROUND CHANGE Evidence is charged to its sender's backlog budget and
// released when the retained message is discarded as stale.
func TestRecoveryBacklogEvidenceAccounting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newRecoveryNet(t, 4, permissionlessConfig())
		splitLock(t, s)
		b, c := s.nodes[1], s.nodes[2]
		claim, evidence := claimFor(t, c.m.preparedCertificate)
		msg := &wireMessage{
			Hash: c.m.parentHash, Code: bft.MsgRoundChange,
			Msg: mustEncode(t, &bft.Subject{View: viewAt(2, 1), PrevHash: c.m.parentHash}), Address: c.b.address, Prepared: claim, Evidence: evidence,
		}
		b.m.storeBacklog(msg, c.b.address)
		require.Equal(t, uint64(len(evidence)), b.m.backlogEvidenceBytes[c.b.address])
		require.Equal(t, uint64(len(evidence)), b.m.backlogTotalEvidenceBytes)

		huge := *msg
		huge.Evidence = make([]byte, maxBacklogEvidenceBytesPerSender)
		b.m.storeBacklog(&huge, c.b.address)
		require.Equal(t, 1, queuedMessages(b.m, c.b.address), "the sender's evidence budget is exhausted")

		b.m.sequence = big.NewInt(3) // the retained message is now old
		b.m.processBacklog()
		require.Zero(t, b.m.backlogTotalEvidenceBytes)
		require.NotContains(t, b.m.backlogEvidenceBytes, c.b.address)
	})
}

// Unavailable parent state is not evidence that a certified block is invalid.
// Preserve the lock on transient execution failure and retry on the next proposal.
func TestRecoveryTransientExecutionFailureRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newRecoveryNet(t, 4, permissionlessConfig())
		x, rcc, _ := recoveryRound(t, s)
		c := s.nodes[2]
		fresh := &bft.Preprepare{View: viewAt(1, 1), Proposal: s.nodes[1].proposal(3), RoundChangeCertificate: rcc}
		c.chain.executionError = errors.New("parent state temporarily unavailable")
		_, err := c.m.verifyRecoveryJustification(fresh)
		require.ErrorIs(t, err, errFreshProposalBelowClaim)
		require.Equal(t, 1, c.executions)
		require.True(t, c.m.isHashLocked())
		require.NotContains(t, c.m.executedProposals, x.Hash())
		require.False(t, c.chain.HasBadBlock(x.Hash()))
		c.chain.executionError = nil
		_, err = c.m.verifyRecoveryJustification(fresh)
		require.ErrorIs(t, err, errFreshProposalBelowClaim)
		require.Equal(t, 2, c.executions)
		require.Contains(t, c.m.executedProposals, x.Hash())
		require.True(t, c.m.isHashLocked())
		_, err = c.m.verifyRecoveryJustification(fresh)
		require.ErrorIs(t, err, errFreshProposalBelowClaim)
		require.Equal(t, 2, c.executions, "a definite successful execution is reused")
	})
}

// Votes are checked against their own round, not the receiving recovery round.
func TestRecoveryCertificateUsesVotingRoundCommittee(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newRecoveryNet(t, 4, permissionlessConfig())
		splitLock(t, s)
		cert := s.nodes[2].m.preparedCertificate
		judge := s.nodes[1].m
		s.committees[1] = []common.Address{s.addrs[1]}
		require.NoError(t, judge.verifyPreparedCertificate(cert, viewAt(1, 1)))
		s.committees[0] = []common.Address{s.addrs[1]}
		require.Error(t, judge.verifyPreparedCertificate(cert, viewAt(1, 1)))
	})
}
