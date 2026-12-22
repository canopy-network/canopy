package bft

import (
	"testing"

	"github.com/canopy-network/canopy/lib"
	"github.com/canopy-network/canopy/lib/crypto"
	"github.com/stretchr/testify/require"
)

func TestAddProposal(t *testing.T) {
	// pre-define some validators to test with
	_, keys, _ := newTestValSet(t, 3)
	// define test cases
	tests := []struct {
		name    string
		detail  string
		preAdd  []*Message
		message *Message
		error   string
	}{
		{
			name:   "obsolete election proposal",
			detail: "deterministic election does not store VRF candidates",
			message: &Message{
				Header: &lib.View{
					Phase:      lib.Phase_ELECTION,
					RootHeight: 1,
				},
				Signature: &lib.Signature{
					PublicKey: keys[1].PublicKey().Bytes(),
				},
			},
			error: "wrong phase",
		},

		{
			name:   "different phase",
			detail: "a message for this view has not yet been received",
			preAdd: []*Message{
				{
					Header: &lib.View{
						Phase: lib.Phase_PROPOSE,
					},
					Signature: &lib.Signature{
						PublicKey: keys[0].PublicKey().Bytes(),
					},
				},
			},
			message: &Message{
				Header: &lib.View{
					Phase: lib.Phase_PRECOMMIT,
				},
				Signature: &lib.Signature{
					PublicKey: keys[1].PublicKey().Bytes(),
				},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// initialize a bft object to test with
			consensus := newTestConsensus(t, Election, 3)
			// pre-add the messages
			for _, add := range test.preAdd {
				require.NoError(t, consensus.bft.AddProposal(add))
			}
			// execute the function call
			err := consensus.bft.AddProposal(test.message)
			// validate if an error is expected
			require.Equal(t, err != nil, test.error != "", err)
			// validate actual error if any
			if err != nil {
				require.ErrorContains(t, err, test.error, err)
				return
			}
			// make a convenience variable for the view of the message
			v := test.message.Header
			// ensure the message was added
			messages := consensus.bft.Proposals[v.Round][phaseToString(v.Phase)]
			require.EqualExportedValues(t, test.message, messages[len(messages)-1])
		})
	}
}

func TestAddProposalElectionOnePerCandidate(t *testing.T) {
	_, keys, _ := newTestValSet(t, 3)
	type add struct {
		signer     int
		rootHeight uint64
	}
	tests := []struct {
		name     string
		detail   string
		adds     []add
		expected []add
	}{
		{
			name:     "duplicate",
			detail:   "the same candidate re-sends its ELECTION message for the same root height",
			adds:     []add{{0, 1}, {0, 1}, {0, 1}},
			expected: []add{{0, 1}},
		},
		{
			name:     "newer root height replaces",
			detail:   "a candidate's ELECTION message for a newer root height replaces its older one",
			adds:     []add{{0, 1}, {1, 1}, {0, 2}},
			expected: []add{{0, 2}, {1, 1}},
		},
		{
			name:     "older root height ignored",
			detail:   "a late ELECTION message for an older root height does not replace the newer one",
			adds:     []add{{0, 3}, {0, 2}},
			expected: []add{{0, 3}},
		},
		{
			name:     "stale root height dropped",
			detail:   "an ELECTION message for a root height older than the local view is never stored",
			adds:     []add{{0, 0}, {1, 1}},
			expected: []add{{1, 1}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c := newTestConsensus(t, Election, 3)
			c.bft.Config.ProposerMode = lib.ProposerModeVRF
			for _, a := range test.adds {
				require.NoError(t, c.bft.AddProposal(&Message{
					Header:    &lib.View{Phase: Election, RootHeight: a.rootHeight},
					Signature: &lib.Signature{PublicKey: keys[a.signer].PublicKey().Bytes()},
				}))
			}
			got := c.bft.Proposals[0][phaseToString(Election)]
			require.Len(t, got, len(test.expected))
			for i, e := range test.expected {
				require.Equal(t, keys[e.signer].PublicKey().Bytes(), got[i].Signature.PublicKey)
				require.Equal(t, e.rootHeight, got[i].Header.RootHeight)
			}
		})
	}
}

func TestProposalsResetForNewCommittee(t *testing.T) {
	c := newTestConsensus(t, Election, 3)
	c.bft.Config.ProposerMode = lib.ProposerModeVRF
	c.bft.RootHeight = 5
	newElection := func(k crypto.PrivateKeyI, round, rootHeight uint64) *Message {
		return &Message{
			Header:    &lib.View{Phase: Election, Round: round, RootHeight: rootHeight},
			Signature: &lib.Signature{PublicKey: k.PublicKey().Bytes()},
		}
	}
	current, early := newElection(c.valKeys[0], 0, 5), newElection(c.valKeys[1], 0, 6)
	require.NoError(t, c.bft.AddProposal(current))
	require.NoError(t, c.bft.AddProposal(early))
	require.NoError(t, c.bft.AddProposal(newElection(c.valKeys[2], 1, 5)))
	// reset into root height 6
	c.bft.ProposalsResetForNewCommittee(6)
	// only the round 0 candidacy sent early for the new view survives
	require.Equal(t, []*Message{early}, c.bft.Proposals[0][phaseToString(Election)])
	require.NotContains(t, c.bft.Proposals, uint64(1))
}

func TestElectionCandidatesBoundedWhileStuck(t *testing.T) {
	c := newTestConsensus(t, Election, 3)
	c.bft.Config.ProposerMode = lib.ProposerModeVRF
	c.setSortitionData(t)
	// simulate a nested chain stuck at one height through many root-chain (NEW_COMMITTEE) resets
	for rootHeight := uint64(1); rootHeight <= 500; rootHeight++ {
		c.bft.RootHeight = rootHeight
		for _, k := range c.valKeys {
			msg := &Message{
				Header: &lib.View{Phase: Election, RootHeight: rootHeight},
				Vrf:    VRF(c.cont.proposers.Addresses, rootHeight, 1, 0, k),
			}
			require.NoError(t, msg.Sign(k))
			// delivered twice, as happens with gossip
			require.NoError(t, c.bft.AddProposal(msg))
			require.NoError(t, c.bft.AddProposal(msg))
		}
		require.Len(t, c.bft.Proposals[0][phaseToString(Election)], len(c.valKeys))
		c.bft.ProposalsResetForNewCommittee(rootHeight + 1)
		require.Empty(t, c.bft.Proposals[0][phaseToString(Election)])
	}
}

func TestGetElectionCandidatesSkipsOtherRootHeights(t *testing.T) {
	c := newTestConsensus(t, Election, 3)
	c.bft.Config.ProposerMode = lib.ProposerModeVRF
	c.setSortitionData(t)
	// every validator sends an ELECTION message at the local root height
	for _, k := range c.valKeys {
		msg := &Message{
			Header: c.view(Election),
			Vrf:    VRF(c.cont.proposers.Addresses, 0, 1, 0, k),
		}
		require.NoError(t, msg.Sign(k))
		require.NoError(t, c.bft.HandleMessage(msg))
	}
	// the hardcoded key set has at least one candidate
	require.NotEmpty(t, c.bft.GetElectionCandidates())
	// the same valid VRFs relabeled with another root height are not candidates
	for _, m := range c.bft.Proposals[0][phaseToString(Election)] {
		m.Header.RootHeight = 2
	}
	require.Empty(t, c.bft.GetElectionCandidates())
}

func TestNewHeightPrunesCandidatesAgainstNewRootHeight(t *testing.T) {
	c := newTestConsensus(t, Election, 3)
	c.bft.Config.ProposerMode = lib.ProposerModeVRF
	newElection := func(k crypto.PrivateKeyI, rootHeight uint64) *Message {
		return &Message{
			Header:    &lib.View{Phase: Election, RootHeight: rootHeight},
			Signature: &lib.Signature{PublicKey: k.PublicKey().Bytes()},
		}
	}
	stale, early := newElection(c.valKeys[0], 1), newElection(c.valKeys[1], 2)
	require.NoError(t, c.bft.AddProposal(stale))
	require.NoError(t, c.bft.AddProposal(early))
	// a proposal from the old view must not survive the reset
	require.NoError(t, c.bft.AddProposal(&Message{Header: &lib.View{Phase: Propose, RootHeight: 1}}))
	// the root chain advances, then triggers a NEW_COMMITTEE reset
	c.cont.rootHeight = 2
	c.bft.NewHeight(true)
	require.Equal(t, uint64(2), c.bft.RootHeight)
	require.Equal(t, []*Message{early}, c.bft.Proposals[0][phaseToString(Election)])
	require.Empty(t, c.bft.Proposals[0][phaseToString(Propose)])
}
