package fsm

import (
	"fmt"
	"math"
	"testing"

	"github.com/canopy-network/canopy/lib"
	"github.com/canopy-network/canopy/lib/crypto"
	"github.com/stretchr/testify/require"
)

func TestBeginBlock(t *testing.T) {
	const stakeAmount = uint64(100)
	tests := []struct {
		name               string
		detail             string
		isGenesis          bool
		protocolVersion    uint64
		setLastCertResults bool
		error              lib.ErrorI
	}{
		{
			name:            "begin_block at genesis",
			detail:          "genesis skips begin block logic",
			protocolVersion: 1,
			isGenesis:       true,
		},
		{
			name:            "begin_block at genesis with invalid protocol version",
			detail:          "genesis skips begin block logic so invalid protocol version does not error",
			protocolVersion: 0,
			isGenesis:       true,
		},
		{
			name:            "begin_block empty certificate results",
			detail:          "the certificate results are empty",
			protocolVersion: 1,
			error:           lib.ErrNilCertResults(),
		},
		{
			name:               "begin_block after genesis",
			detail:             "after genesis with a valid protocol version",
			protocolVersion:    1,
			setLastCertResults: true,
		},
		{
			name:            "begin_block after genesis with invalid protocol version",
			detail:          "after genesis with an invalid protocol version will return error",
			protocolVersion: 0,
			error:           ErrInvalidProtocolVersion(),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var (
				expectedCommitteeMint, expectedDAOMint uint64
			)
			// create a state machine instance with default parameters
			sm := newSingleAccountStateMachine(t)
			// set the last certificate results in the indexer
			if test.setLastCertResults {
				qc := &lib.QuorumCertificate{
					Header: &lib.View{Height: sm.height},
					Results: &lib.CertificateResult{RewardRecipients: &lib.RewardRecipients{
						PaymentPercents: []*lib.PaymentPercents{{
							Address: newTestAddressBytes(t),
							Percent: 100,
						}},
					}},
				}
				// track the supply
				supply := &Supply{}
				// for 4 validators
				for i := 0; i < 4; i++ {
					// set the validator
					require.NoError(t, sm.SetValidators([]*Validator{{
						Address:      newTestAddressBytes(t, i),
						PublicKey:    newTestPublicKeyBytes(t, i),
						StakedAmount: 100,
						Committees:   []uint64{lib.CanopyChainId},
					}}, supply))
					// set the committee member
					require.NoError(t, sm.SetCommitteeMember(newTestAddress(t, i), lib.CanopyChainId, 100))
				}
				// set the supply in state
				require.NoError(t, sm.SetSupply(supply))
				// create an aggregate signature
				// get the committee members
				committee, err := sm.GetCommitteeMembers(lib.CanopyChainId)
				require.NoError(t, err)
				// create a copy of the multikey
				mk := committee.MultiKey.Copy()
				// only sign with 3/4 to exercise non-signer handling
				for i := 0; i < 3; i++ {
					privateKey := newTestKeyGroup(t, i).PrivateKey
					// search for the proper index for the signer
					for j, pubKey := range mk.PublicKeys() {
						// if found, add the signer
						if privateKey.PublicKey().Equals(pubKey) {
							// sign the qc
							require.NoError(t, mk.AddSigner(privateKey.Sign(qc.SignBytes()), j))
						}
					}
				}
				// aggregate the signature
				aggSig, e := mk.AggregateSignatures()
				require.NoError(t, e)
				// attach the signature to the message
				qc.Signature = &lib.AggregateSignature{
					Signature: aggSig,
					Bitmap:    mk.Bitmap(),
				}
				require.NoError(t, sm.store.(lib.StoreI).IndexQC(qc))
			}
			// commit the store
			_, err := sm.store.(lib.StoreI).Commit()
			require.NoError(t, err)
			sm.height += 1
			// set protocol version
			sm.ProtocolVersion = test.protocolVersion
			// if at genesis, set height to 1
			if test.isGenesis {
				sm.height = 1
			}
			// get last validator set for begin block
			// ensure expected error on function call
			_, err = sm.BeginBlock()
			if test.error != nil {
				return
			}
			// check committee reward
			if !test.isGenesis {
				expectedCommitteeMint, expectedDAOMint = sm.calculateRewardPerCommittee(t, 1)
			}
			// check canopy reward pool for proper mint
			canopyRewardPool, err := sm.GetPool(lib.CanopyChainId)
			require.NoError(t, err)
			require.Equal(t, expectedCommitteeMint, canopyRewardPool.Amount, fmt.Sprintf("%d, %d", expectedCommitteeMint, canopyRewardPool.Amount))
			// check DAO reward pool for proper mint
			daoRewardPool, err := sm.GetPool(lib.DAOPoolID)
			require.NoError(t, err)
			require.Equal(t, expectedDAOMint, daoRewardPool.Amount)
		})
	}
}

func TestHandleCertificateResultsNilGuards(t *testing.T) {
	tests := []struct {
		name     string
		qc       *lib.QuorumCertificate
		expected lib.ErrorI
	}{
		{
			name: "nil header",
			qc: &lib.QuorumCertificate{
				Results: &lib.CertificateResult{
					RewardRecipients: &lib.RewardRecipients{
						PaymentPercents: []*lib.PaymentPercents{{
							Address: newTestAddressBytes(t),
							ChainId: lib.CanopyChainId,
							Percent: 100,
						}},
					},
				},
			},
			expected: lib.ErrEmptyView(),
		},
		{
			name: "nil reward recipients",
			qc: &lib.QuorumCertificate{
				Header: &lib.View{
					ChainId:    lib.CanopyChainId,
					Height:     1,
					RootHeight: 1,
				},
				Results: &lib.CertificateResult{},
			},
			expected: lib.ErrNilRewardRecipients(),
		},
		{
			name: "nil payment percent entry",
			qc: &lib.QuorumCertificate{
				Header: &lib.View{
					ChainId:    lib.CanopyChainId,
					Height:     1,
					RootHeight: 1,
				},
				Results: &lib.CertificateResult{
					RewardRecipients: &lib.RewardRecipients{
						PaymentPercents: []*lib.PaymentPercents{
							nil,
						},
					},
				},
			},
			expected: lib.ErrInvalidPercentAllocation(),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sm := newSingleAccountStateMachine(t)
			var err lib.ErrorI
			require.NotPanics(t, func() {
				err = sm.HandleCertificateResults(test.qc, nil)
			})
			require.Equal(t, test.expected, err)
		})
	}
}

// TestHandleCertificateResultsNonSignerRewardPolicy() verifies configurable reward handling for validators that did not sign.
func TestHandleCertificateResultsNonSignerRewardPolicy(t *testing.T) {
	const stakeAmount = uint64(100)
	keyGroups := newTestKeyGroups(t, 4)
	validators := make([]*Validator, 0, len(keyGroups))
	consensusValidators := make([]*lib.ConsensusValidator, 0, len(keyGroups))
	for _, keyGroup := range keyGroups {
		validator := &Validator{
			Address:      keyGroup.Address.Bytes(),
			PublicKey:    keyGroup.PublicKey.Bytes(),
			StakedAmount: stakeAmount,
			Committees:   []uint64{lib.CanopyChainId},
		}
		validators = append(validators, validator)
		consensusValidators = append(consensusValidators, &lib.ConsensusValidator{
			PublicKey:   validator.PublicKey,
			VotingPower: validator.StakedAmount,
		})
	}
	committee, err := lib.NewValidatorSet(&lib.ConsensusValidators{ValidatorSet: consensusValidators})
	require.NoError(t, err)

	for _, test := range []struct {
		name     string
		preserve bool
		expected uint64
	}{
		{name: "legacy reduction by default", expected: 75},
		{name: "governance preserves rewards", preserve: true, expected: 100},
	} {
		t.Run(test.name, func(t *testing.T) {
			sm := newTestStateMachine(t)
			params, err := sm.GetParamsCons()
			require.NoError(t, err)
			params.PreserveNonSignerRewards = test.preserve
			require.NoError(t, sm.SetParamsCons(params))
			qc := newTestQC(t, testQCParams{
				height:        1,
				idxSigned:     map[int]bool{0: true, 1: true, 2: true, 3: false},
				committeeKeys: keyGroups,
				committee:     validators,
				results: &lib.CertificateResult{
					RewardRecipients: &lib.RewardRecipients{
						PaymentPercents: []*lib.PaymentPercents{{
							Address: newTestAddressBytes(t, 4),
							ChainId: sm.Config.ChainId,
							Percent: 100,
						}},
					},
				},
			})

			require.NoError(t, sm.HandleCertificateResults(qc, &committee))
			require.Equal(t, test.expected, qc.Results.RewardRecipients.PaymentPercents[0].Percent)

			committeeData, err := sm.GetCommitteeData(lib.CanopyChainId)
			require.NoError(t, err)
			require.Len(t, committeeData.PaymentPercents, 1)
			require.Equal(t, test.expected, committeeData.PaymentPercents[0].Percent)

			nonSigners, err := sm.GetNonSigners()
			require.NoError(t, err)
			require.Len(t, nonSigners, 1)
			require.Equal(t, uint64(1), nonSigners[0].Counter)
		})
	}
}

func TestEndBlock(t *testing.T) {
	// generate committee data for testing
	committeeData := []*lib.CommitteeData{
		{
			ChainId:                lib.CanopyChainId,
			LastChainHeightUpdated: 1,
			LastRootHeightUpdated:  2,
			PaymentPercents: []*lib.PaymentPercents{
				{Address: newTestAddressBytes(t, 1), ChainId: lib.CanopyChainId, Percent: 100},
			},
		},
		{
			ChainId:                lib.CanopyChainId,
			LastChainHeightUpdated: 2,
			LastRootHeightUpdated:  2,
			PaymentPercents: []*lib.PaymentPercents{
				{Address: newTestAddressBytes(t, 2), ChainId: lib.CanopyChainId, Percent: 100},
			},
		},
		{
			ChainId:                lib.CanopyChainId,
			LastChainHeightUpdated: 3,
			LastRootHeightUpdated:  2,
			PaymentPercents: []*lib.PaymentPercents{
				{Address: newTestAddressBytes(t, 3), ChainId: lib.CanopyChainId, Percent: 100},
			},
		},
	}
	// create test cases
	tests := []struct {
		name                  string
		detail                string
		height                uint64
		previousProposers     [][]byte
		committeeRewardAmount uint64
		committeeData         []*lib.CommitteeData
		validators            []*Validator
		error                 lib.ErrorI
	}{
		{
			name:              "genesis",
			detail:            "no previous proposers, no committee reward/data, no max paused validators, no unstaking validators",
			previousProposers: [][]byte{{}, {}, {}, {}, {}},
		},
		{
			name:   "after genesis, with previous proposers",
			detail: "with previous proposers, no committee reward/data, no max paused validators, no unstaking validators",
			previousProposers: [][]byte{
				newTestAddressBytes(t, 1),
				newTestAddressBytes(t, 2),
				newTestAddressBytes(t, 3),
				newTestAddressBytes(t, 4),
				newTestAddressBytes(t, 5),
			},
		},
		{
			name:                  "after genesis, with committee reward and data",
			detail:                "no previous proposers, with committee reward/data, no max paused validators, no unstaking validators",
			committeeRewardAmount: 100,
			committeeData:         committeeData,
			previousProposers:     [][]byte{{}, {}, {}, {}, {}},
		},
		{
			name:              "after genesis, with committee data and NO reward",
			detail:            "no previous proposers, with committee data and NO reward, no max paused validators, no unstaking validators",
			committeeData:     committeeData,
			previousProposers: [][]byte{{}, {}, {}, {}, {}},
		},
		{
			name:              "after genesis, with a max paused validator",
			detail:            "no previous proposers, no committee data/reward, one max paused validators, no unstaking validators",
			committeeData:     committeeData,
			height:            1,
			previousProposers: [][]byte{{}, {}, {}, {}, {}},
			validators: []*Validator{{
				Address:         newTestAddressBytes(t),
				NetAddress:      "http://localhost:8081",
				StakedAmount:    100,
				MaxPausedHeight: 1,
				Output:          newTestAddressBytes(t),
			}},
		},
		{
			name:              "after genesis, with an unstaking validator",
			detail:            "no previous proposers, no committee data/reward, no max paused validators, one unstaking validators",
			committeeData:     committeeData,
			height:            1,
			previousProposers: [][]byte{{}, {}, {}, {}, {}},
			validators: []*Validator{{
				Address:         newTestAddressBytes(t),
				NetAddress:      "http://localhost:8081",
				StakedAmount:    100,
				UnstakingHeight: 1,
				Output:          newTestAddressBytes(t),
			}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var unstakingHeight, maxPauseHeight uint64
			// save the original validator
			if len(test.validators) > 0 {
				unstakingHeight = test.validators[0].UnstakingHeight
				maxPauseHeight = test.validators[0].MaxPausedHeight
			}
			// create a test proposer address
			proposerAddress := newTestAddress(t).Bytes()
			// create a state machine instance with default parameters
			sm := newSingleAccountStateMachine(t)

			// STEP 0) inject the test data into state
			func() {
				// set height
				sm.height = test.height
				// set last proposers
				require.NoError(t, sm.SetLastProposers(&lib.Proposers{
					Addresses: test.previousProposers,
				}))
				// set the committee reward
				require.NoError(t, sm.MintToPool(lib.CanopyChainId, test.committeeRewardAmount))
				// set the committee data
				for _, d := range test.committeeData {
					require.NoError(t, sm.UpsertCommitteeData(d))
				}
				// set the validators
				for _, v := range test.validators {
					if v.MaxPausedHeight != 0 {
						require.NoError(t, sm.SetValidatorPaused(crypto.NewAddress(v.Address), v, v.MaxPausedHeight))
					}
					if v.UnstakingHeight != 0 {
						require.NoError(t, sm.SetValidatorUnstaking(crypto.NewAddress(v.Address), v, v.UnstakingHeight))
					}
				}
			}()

			// STEP 1) run function call and check for expected error
			_, err := sm.EndBlock(proposerAddress)
			func() { require.Equal(t, test.error, err) }()

			// STEP 2) validate the update of addresses who proposed the block
			func() {
				// generate expected proposers
				test.previousProposers[test.height%5] = proposerAddress
				// retrieve actual proposers
				lastProposers, err := sm.GetLastProposers()
				require.NoError(t, err)
				// validate equality between the expected and got
				require.Equal(t, test.previousProposers, lastProposers.Addresses)
			}()

			// STEP 3) validate the distribution of the committee rewards based on the various Committee Data
			for _, d := range test.committeeData {
				for _, paymentPercents := range d.PaymentPercents {
					valParams, e := sm.GetParamsVal()
					require.NoError(t, e)
					// get the account that should have been minted to
					acc, e := sm.GetAccount(crypto.NewAddress(paymentPercents.Address))
					require.NoError(t, e)
					// full_reward = ROUND_DOWN( percentage / number_of_samples * available_reward )
					fullReward := uint64(float64(paymentPercents.Percent) / float64(len(committeeData)*100) * float64(test.committeeRewardAmount))
					// if not compounding, use the early withdrawal reward
					earlyWithdrawalReward := lib.Uint64ReducePercentage(fullReward, valParams.EarlyWithdrawalPenalty)
					// compare got and expected
					require.Equal(t, earlyWithdrawalReward, acc.Amount)
				}
			}

			// STEP 4) validate the force unstaking of validators who have been paused for MaxPauseBlocks
			func() {
				// if testing with validators with a max pause height
				if len(test.validators) == 0 || maxPauseHeight == 0 {
					return
				}
				// ensure validator no longer exists in state
				val, err := sm.GetValidator(crypto.NewAddress(test.validators[0].Address))
				require.NoError(t, err)
				// ensure was force unstaked
				require.True(t, val.UnstakingHeight != 0)
			}()

			// STEP 5) delete validators who are finishing unstaking
			func() {
				// if testing with validators with a max pause height
				if len(test.validators) == 0 || unstakingHeight == 0 {
					return
				}
				// ensure validator no longer exists in state
				exists, err := sm.GetValidatorExists(crypto.NewAddress(test.validators[0].Address))
				require.NoError(t, err)
				// ensure no longer exists after unstaking
				require.False(t, exists)
				// ensure output address has staked funds
				balance, err := sm.GetAccountBalance(crypto.NewAddress(test.validators[0].Output))
				require.NoError(t, err)
				require.Equal(t, test.validators[0].StakedAmount, balance)
			}()
		})
	}
}

func TestCheckProtocolVersion(t *testing.T) {
	tests := []struct {
		name                  string
		detail                string
		localProtocolVersion  uint64
		localHeight           uint64
		protocolVersion       uint64
		protocolVersionHeight uint64
		error                 lib.ErrorI
	}{
		{
			name:        "same protocol version before height",
			detail:      "local protocol version == protocol version && local height < protocol version height. Like someone upgrading before the required height",
			localHeight: 0, localProtocolVersion: 1,
			protocolVersionHeight: 1, protocolVersion: 1,
			error: nil,
		},
		{
			name:        "same protocol version at height",
			detail:      "local protocol version == protocol version && local height == protocol version height. Like someone on the proper version at the upgrade height",
			localHeight: 1, localProtocolVersion: 1,
			protocolVersionHeight: 1, protocolVersion: 1,
			error: nil,
		},
		{
			name:        "same protocol version at future height",
			detail:      "local protocol version == protocol version && local height > protocol version height. Like someone on the proper version after the upgrade height",
			localHeight: 2, localProtocolVersion: 1,
			protocolVersionHeight: 1, protocolVersion: 1,
			error: nil,
		},
		{
			name:        "higher local protocol version before height",
			detail:      "local protocol version > protocol version && local height < protocol version height. Like someone beyond upgraded",
			localHeight: 0, localProtocolVersion: 2,
			protocolVersionHeight: 1, protocolVersion: 1,
			error: nil,
		},
		{
			name:        "same protocol version at height",
			detail:      "local protocol version : protocol version && local height == protocol version height. Like someone beyond upgraded at the upgrade height",
			localHeight: 1, localProtocolVersion: 2,
			protocolVersionHeight: 1, protocolVersion: 1,
			error: nil,
		},
		{
			name:        "same protocol version at future height",
			detail:      "local protocol version > protocol version && local height > protocol version height. Like someone upgraded before the change parameter txn sent",
			localHeight: 2, localProtocolVersion: 2,
			protocolVersionHeight: 1, protocolVersion: 1,
			error: nil,
		},
		{
			name:        "higher protocol version before height",
			detail:      "local protocol version < protocol version && local height < protocol version height. Like someone not upgraded before the required height",
			localHeight: 0, localProtocolVersion: 0,
			protocolVersionHeight: 1, protocolVersion: 1,
			error: nil,
		},
		{
			name:        "higher protocol version at height",
			detail:      "local protocol version < protocol version && local height == protocol version height. Like someone not upgraded at the required height",
			localHeight: 1, localProtocolVersion: 0,
			protocolVersionHeight: 1, protocolVersion: 1,
			error: ErrInvalidProtocolVersion(),
		},
		{
			name:        "higher protocol version after height",
			detail:      "local protocol version < protocol version && local height == protocol version height. Like someone not upgraded after the required height",
			localHeight: 2, localProtocolVersion: 0,
			protocolVersionHeight: 1, protocolVersion: 1,
			error: ErrInvalidProtocolVersion(),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// create a state machine instance with default parameters
			sm := newSingleAccountStateMachine(t)
			// set the local protocol version
			sm.ProtocolVersion = test.localProtocolVersion
			// set the local height
			sm.height = test.localHeight
			// get consensus params
			consParams, err := sm.GetParamsCons()
			require.NoError(t, err)
			// set the protocol version in state
			consParams.ProtocolVersion = NewProtocolVersion(test.protocolVersionHeight, test.protocolVersion)
			require.NoError(t, sm.SetParamsCons(consParams))
			// run the function call and ensure expected error is returned
			require.Equal(t, test.error, sm.CheckProtocolVersion())
		})
	}
}

func TestForceUnstakeMaxPaused(t *testing.T) {
	tests := []struct {
		name            string
		detail          string
		preset          []*Validator
		expected        []*Validator
		unstakingBlocks uint64
		height          uint64
	}{
		{
			name:   "single validator",
			detail: "only 1 validator",
			preset: []*Validator{
				{
					Address:         newTestAddressBytes(t),
					MaxPausedHeight: 2,
				},
			},
			expected: []*Validator{
				{
					Address:         newTestAddressBytes(t),
					MaxPausedHeight: 0,
					UnstakingHeight: 3,
				},
			},
			height:          2,
			unstakingBlocks: 1,
		},
		{
			name:   "multi validator all max paused",
			detail: "multiple validators all max paused",
			preset: []*Validator{
				{
					Address:         newTestAddressBytes(t),
					MaxPausedHeight: 2,
				},
				{
					Address:         newTestAddressBytes(t, 1),
					MaxPausedHeight: 2,
				},
			},
			expected: []*Validator{
				{
					Address:         newTestAddressBytes(t),
					MaxPausedHeight: 0,
					UnstakingHeight: 3,
				},
				{
					Address:         newTestAddressBytes(t, 1),
					MaxPausedHeight: 0,
					UnstakingHeight: 3,
				},
			},
			height:          2,
			unstakingBlocks: 1,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// create a state machine instance with default parameters
			sm := newTestStateMachine(t)
			// set the height
			sm.height = test.height
			// set the unstaking blocks
			require.NoError(t, sm.UpdateParam(ParamSpaceVal, ParamUnstakingBlocks, &lib.UInt64Wrapper{Value: test.unstakingBlocks}))
			// get the validator params
			valParams, err := sm.GetParamsVal()
			require.NoError(t, err)
			// for each validator
			for _, val := range test.preset {
				// preset the validators as paused
				require.NoError(t, sm.SetValidatorPaused(crypto.NewAddress(val.Address), val, sm.Height()))
			}
			// execute the function call
			require.NoError(t, sm.ForceUnstakeMaxPaused())
			// validate the effects
			for _, expected := range test.expected {
				address := crypto.NewAddress(expected.Address)
				// get the validator from state
				got, e := sm.GetValidator(address)
				require.NoError(t, e)
				// compare got vs expected
				require.EqualExportedValues(t, expected, got)
				// validate pause key removed
				bz, e := sm.Get(KeyForPaused(sm.Height(), address))
				require.NoError(t, e)
				require.Len(t, bz, 0)
				// validate not paused on structure
				require.Zero(t, expected.MaxPausedHeight)
				// calculate the expected unstaking height
				expectedUnstakingHeight := valParams.UnstakingBlocks + sm.height
				// validate unstaking on structure
				require.Equal(t, expectedUnstakingHeight, expected.UnstakingHeight)
				// validate unstaking key exists
				bz, e = sm.Get(KeyForUnstaking(expectedUnstakingHeight, address))
				require.NoError(t, e)
				require.Len(t, bz, 1)
			}
		})
	}
}

func TestForceUnstakeMaxPausedClearsStaleMarkers(t *testing.T) {
	sm := newTestStateMachine(t)
	addr := newTestAddress(t)
	laterHeight := sm.Height() + 1
	require.NoError(t, sm.SetValidatorPaused(addr, &Validator{Address: addr.Bytes()}, laterHeight))
	staleKeys := [][]byte{KeyForPaused(sm.Height(), addr), KeyForPaused(sm.Height(), newTestAddress(t, 1))}
	for _, key := range staleKeys {
		require.NoError(t, sm.Set(key, []byte{1}))
	}

	require.NoError(t, sm.ForceUnstakeMaxPaused())
	for _, key := range staleKeys {
		value, err := sm.Get(key)
		require.NoError(t, err)
		require.Nil(t, value)
	}
	validator, err := sm.GetValidator(addr)
	require.NoError(t, err)
	require.Equal(t, laterHeight, validator.MaxPausedHeight)
	require.Zero(t, validator.UnstakingHeight)
	value, err := sm.Get(KeyForPaused(laterHeight, addr))
	require.NoError(t, err)
	require.NotEmpty(t, value)
}

func TestForceUnstakeMaxPausedPreservesMarkerOnLookupError(t *testing.T) {
	sm := newTestStateMachine(t)
	addr := newTestAddress(t)
	key := KeyForPaused(sm.Height(), addr)
	require.NoError(t, sm.Set(key, []byte{1}))
	require.NoError(t, sm.Set(KeyForValidator(addr), []byte{0xff}))
	require.Error(t, sm.ForceUnstakeMaxPaused())
	value, err := sm.Get(key)
	require.NoError(t, err)
	require.NotEmpty(t, value)
}

func TestForceUnstakeMaxPausedSkipsMalformedKey(t *testing.T) {
	sm := newTestStateMachine(t)
	sm.height = 2

	require.NoError(t, sm.UpdateParam(ParamSpaceVal, ParamUnstakingBlocks, &lib.UInt64Wrapper{Value: 1}))

	addr := newTestAddress(t)
	val := &Validator{
		Address:         addr.Bytes(),
		MaxPausedHeight: sm.Height(),
	}
	require.NoError(t, sm.SetValidatorPaused(addr, val, sm.Height()))

	// malformed length-prefixed segment under paused prefix (triggers decode panic without guard)
	badKey := append(PausedPrefix(sm.Height()), 0xff)
	require.NoError(t, sm.Set(badKey, []byte{0x1}))

	require.NoError(t, sm.ForceUnstakeMaxPaused())

	// malformed key should be deleted instead of halting end-block logic
	gotBad, err := sm.Get(badKey)
	require.NoError(t, err)
	require.Nil(t, gotBad)

	updated, err := sm.GetValidator(addr)
	require.NoError(t, err)
	require.Zero(t, updated.MaxPausedHeight)
	require.Equal(t, uint64(3), updated.UnstakingHeight)
}

func TestLastProposers(t *testing.T) {
	tests := []struct {
		name              string
		detail            string
		height            uint64
		newProposer       []byte
		previousProposers [][]byte
		expectedProposers [][]byte
	}{
		{
			name:              "genesis",
			detail:            "no previous proposers",
			height:            0,
			newProposer:       newTestAddressBytes(t),
			expectedProposers: [][]byte{newTestAddressBytes(t), {}, {}, {}, {}},
		},
		{
			name:              "after genesis",
			detail:            "1 previous proposer",
			height:            1,
			newProposer:       newTestAddressBytes(t),
			previousProposers: [][]byte{newTestAddressBytes(t, 1), {}, {}, {}, {}},
			expectedProposers: [][]byte{newTestAddressBytes(t, 1), newTestAddressBytes(t), {}, {}, {}},
		},
		{
			name:              "with previous proposers",
			detail:            "with 5 previous proposers",
			height:            5,
			newProposer:       newTestAddressBytes(t),
			previousProposers: [][]byte{newTestAddressBytes(t, 1), newTestAddressBytes(t, 2), newTestAddressBytes(t, 3), newTestAddressBytes(t, 4), newTestAddressBytes(t, 5)},
			expectedProposers: [][]byte{newTestAddressBytes(t), newTestAddressBytes(t, 2), newTestAddressBytes(t, 3), newTestAddressBytes(t, 4), newTestAddressBytes(t, 5)},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// create a state machine instance with default parameters
			sm := newSingleAccountStateMachine(t)
			// set the local height
			sm.height = test.height
			// set previous proposers (if any)
			if test.previousProposers != nil {
				require.NoError(t, sm.SetLastProposers(&lib.Proposers{
					Addresses: test.previousProposers,
				}))
			}
			// update previous proposers
			require.NoError(t, sm.UpdateLastProposers(test.newProposer))
			// retrieve the last proposers from state
			lastProposers, err := sm.GetLastProposers()
			require.NoError(t, err)
			// ensure expected
			require.Equal(t, test.expectedProposers, lastProposers.Addresses)
		})
	}
}

func (s *StateMachine) calculateRewardPerCommittee(t *testing.T, numberOfSubsidizedCommittees int) (mintAmountPerCommittee uint64, daoCut uint64) {
	govParams, err := s.GetParamsGov()
	require.NoError(t, err)
	config := s.Config.StateMachineConfig
	// calculate the number of halvenings
	var halvenings float64
	if config.BlocksPerHalvening > 0 {
		halvenings = float64(s.height / config.BlocksPerHalvening)
	}
	// each halving, the reward is divided by 2
	totalMintAmount := uint64(float64(config.InitialTokensPerBlock) / math.Pow(2, halvenings))
	// calculate the amount left for the committees after the parameterized DAO cut
	mintAmountAfterDAOCut := lib.Uint64ReducePercentage(totalMintAmount, govParams.DaoRewardPercentage)
	// calculate the DAO cut
	daoCut = totalMintAmount - mintAmountAfterDAOCut
	// calculate the amount given to each qualifying committee
	mintAmountPerCommittee = mintAmountAfterDAOCut / uint64(numberOfSubsidizedCommittees)
	return
}
