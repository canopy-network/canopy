package fsm

import (
	"github.com/canopy-network/canopy/lib"
	"github.com/canopy-network/canopy/lib/crypto"
	"github.com/stretchr/testify/require"
	"math"
	"slices"
	"testing"
)

func TestGetValidator(t *testing.T) {
	tests := []struct {
		name   string
		detail string
		preset *Validator
		tryGet crypto.AddressI
		error  string
	}{
		{
			name:   "no preset",
			detail: "no validator was not preset so not exists",
			tryGet: newTestAddress(t),
			error:  "validator does not exist",
		},
		{
			name:   "different validator",
			detail: "the validator that was preset doesn't correspond with the tryGet",
			preset: &Validator{
				Address:      newTestAddressBytes(t),
				StakedAmount: 100,
				Committees:   []uint64{lib.CanopyChainId},
			},
			tryGet: newTestAddress(t, 1),
			error:  "validator does not exist",
		},
		{
			name:   "single validator",
			detail: "set and get a single validator",
			preset: &Validator{
				Address:      newTestAddressBytes(t),
				StakedAmount: 100,
				Committees:   []uint64{lib.CanopyChainId},
			},
			tryGet: newTestAddress(t),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// create a test state machine
			sm := newTestStateMachine(t)
			// set the validator
			if test.preset != nil {
				require.NoError(t, sm.SetValidator(test.preset))
			}
			// execute the function call
			got, err := sm.GetValidator(test.tryGet)
			// validate the expected error
			require.Equal(t, test.error != "", err != nil, err)
			if err != nil {
				require.ErrorContains(t, err, test.error)
				return
			}
			require.EqualExportedValues(t, test.preset, got)
		})
	}
}

func TestGetValidatorExists(t *testing.T) {
	tests := []struct {
		name   string
		detail string
		preset *Validator
		tryGet crypto.AddressI
		exists bool
	}{
		{
			name:   "no preset",
			detail: "no validator was not preset so not exists",
			tryGet: newTestAddress(t),
			exists: false,
		},
		{
			name:   "different valdiator",
			detail: "the validator that was preset doesn't correspond with the tryGet",
			preset: &Validator{
				Address:      newTestAddressBytes(t),
				StakedAmount: 100,
				Committees:   []uint64{lib.CanopyChainId},
			},
			tryGet: newTestAddress(t, 1),
			exists: false,
		},
		{
			name:   "single validator",
			detail: "set and get a single validator",
			preset: &Validator{
				Address:      newTestAddressBytes(t),
				StakedAmount: 100,
				Committees:   []uint64{lib.CanopyChainId},
			},
			tryGet: newTestAddress(t),
			exists: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// create a test state machine
			sm := newTestStateMachine(t)
			// set the validator
			if test.preset != nil {
				require.NoError(t, sm.SetValidator(test.preset))
			}
			// execute the function call
			got, err := sm.GetValidatorExists(test.tryGet)
			require.NoError(t, err)
			// compare got vs expected
			require.Equal(t, test.exists, got)
		})
	}
}

func TestSetGetValidators(t *testing.T) {
	const amount = uint64(100)
	tests := []struct {
		name           string
		detail         string
		preset         []*Validator
		expectedSupply *Supply
	}{
		{
			name:   "validators (non-delegate)",
			detail: "set and get validators (non-delegate)",
			preset: []*Validator{
				{
					Address:      newTestAddressBytes(t),
					PublicKey:    newTestPublicKeyBytes(t),
					StakedAmount: amount + 2,
					Committees:   []uint64{lib.CanopyChainId, 2},
				},
				{
					Address:      newTestAddressBytes(t, 1),
					PublicKey:    newTestPublicKeyBytes(t),
					StakedAmount: amount + 1,
					Committees:   []uint64{lib.CanopyChainId, 2},
				},
				{
					Address:      newTestAddressBytes(t, 2),
					PublicKey:    newTestPublicKeyBytes(t),
					StakedAmount: amount,
					Committees:   []uint64{lib.CanopyChainId, 2},
				},
			},
			expectedSupply: &Supply{
				Total:  amount*3 + 3,
				Staked: amount*3 + 3,
				CommitteeStaked: []*Pool{
					{
						Id:     lib.CanopyChainId,
						Amount: amount*3 + 3,
					},
					{
						Id:     2,
						Amount: amount*3 + 3,
					},
				},
			},
		},
		{
			name:   "delegates",
			detail: "set and get delegates",
			preset: []*Validator{
				{
					Address:      newTestAddressBytes(t),
					PublicKey:    newTestPublicKeyBytes(t),
					StakedAmount: amount + 2,
					Delegate:     true,
					Committees:   []uint64{lib.CanopyChainId, 2},
				},
				{
					Address:      newTestAddressBytes(t, 1),
					PublicKey:    newTestPublicKeyBytes(t),
					StakedAmount: amount + 1,
					Delegate:     true,
					Committees:   []uint64{lib.CanopyChainId, 2},
				},
				{
					Address:      newTestAddressBytes(t, 2),
					PublicKey:    newTestPublicKeyBytes(t),
					StakedAmount: amount,
					Delegate:     true,
					Committees:   []uint64{lib.CanopyChainId, 2},
				},
			},
			expectedSupply: &Supply{
				Total:         amount*3 + 3,
				Staked:        amount*3 + 3,
				DelegatedOnly: amount*3 + 3,
				CommitteeStaked: []*Pool{
					{
						Id:     lib.CanopyChainId,
						Amount: amount*3 + 3,
					},
					{
						Id:     2,
						Amount: amount*3 + 3,
					},
				},
				CommitteeDelegatedOnly: []*Pool{
					{
						Id:     lib.CanopyChainId,
						Amount: amount*3 + 3,
					},
					{
						Id:     2,
						Amount: amount*3 + 3,
					},
				},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// create a test state machine
			sm := newTestStateMachine(t)
			// set the validators
			if test.preset != nil {
				// convenience variable for supply
				supply := &Supply{}
				require.NoError(t, sm.SetValidators(test.preset, supply))
				// set the supply
				require.NoError(t, sm.SetSupply(supply))
			}
			// execute the function call
			got, err := sm.GetValidators()
			require.NoError(t, err)
			// sort got by stake
			slices.SortFunc(got, func(a *Validator, b *Validator) int {
				switch {
				case a.StakedAmount == b.StakedAmount:
					return 0
				case a.StakedAmount < b.StakedAmount:
					return 1
				default:
					return -1
				}
			})
			// compare got vs expected
			for i, v := range got {
				require.EqualExportedValues(t, test.preset[i], v)
			}
			var set lib.ValidatorSet
			if test.preset[0].Delegate {
				// get delegates from state
				set, err = sm.GetDelegates(lib.CanopyChainId)
			} else {
				// get committee from state
				set, err = sm.GetCommitteeMembers(lib.CanopyChainId)
			}
			require.NoError(t, err)
			for i, member := range set.ValidatorSet.ValidatorSet {
				require.Equal(t, test.preset[i].PublicKey, member.PublicKey)
				require.Equal(t, test.preset[i].StakedAmount, member.VotingPower)
			}
			gotSupply, err := sm.GetSupply()
			require.NoError(t, err)
			// compare supply
			require.EqualExportedValues(t, test.expectedSupply, gotSupply)
		})
	}
}

func TestGetCurrentValidatorsReturnsSharedCacheSliceOnCollision(t *testing.T) {
	sm := newTestStateMachine(t)
	sm.cache.sharedCache = newValidatorSharedCache()
	sm.cache.sharedValidatorSet = 5

	require.NoError(t, sm.SetValidator(&Validator{
		Address:      newTestAddressBytes(t),
		StakedAmount: 100,
		Committees:   []uint64{lib.CanopyChainId},
	}))

	cached := []*Validator{{
		Address:      newTestAddressBytes(t, 1),
		StakedAmount: 200,
		Committees:   []uint64{lib.CanopyChainId},
	}}
	sm.cache.sharedCache.sets[sm.cache.sharedValidatorSet] = cached

	got, err := sm.getCurrentValidators()
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Same(t, cached[0], got[0])
	require.Same(t, cached[0], sm.cache.liveValidators[0])
}

func TestGetValidatorsPaginated(t *testing.T) {
	const amount = uint64(100)
	tests := []struct {
		name            string
		detail          string
		validators      []*Validator
		pageParams      lib.PageParams
		expectedAddress [][]byte
		filters         lib.ValidatorFilters
	}{
		{
			name:       "no validators",
			detail:     "test when there exists no validators in the state",
			validators: nil,
			pageParams: lib.PageParams{
				PageNumber: 1,
				PerPage:    100,
			},
		},
		{
			name:   "multi-validator",
			detail: "test with multiple validators and default page params",
			validators: []*Validator{
				{
					Address:      newTestAddressBytes(t),
					StakedAmount: amount,
				},
				{
					Address:      newTestAddressBytes(t, 1),
					StakedAmount: amount,
				},
				{
					Address:      newTestAddressBytes(t, 2),
					StakedAmount: amount,
				},
			},
			expectedAddress: [][]byte{
				newTestAddressBytes(t),
				newTestAddressBytes(t, 2),
				newTestAddressBytes(t, 1),
			},
			pageParams: lib.PageParams{
				PageNumber: 1,
				PerPage:    100,
			},
		},
		{
			name:   "multi-validator filter paused",
			detail: "test with multiple validators and default page params, filtering paused",
			validators: []*Validator{
				{
					Address:      newTestAddressBytes(t),
					StakedAmount: amount,
				},
				{
					Address:         newTestAddressBytes(t, 1),
					StakedAmount:    amount,
					MaxPausedHeight: 1,
				},
				{
					Address:         newTestAddressBytes(t, 2),
					StakedAmount:    amount,
					UnstakingHeight: 1,
				},
			},
			expectedAddress: [][]byte{
				newTestAddressBytes(t),
				newTestAddressBytes(t, 2),
			},
			pageParams: lib.PageParams{
				PageNumber: 1,
				PerPage:    100,
			},
			filters: lib.ValidatorFilters{
				Paused: lib.FilterOption_Exclude,
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// create a test state machine
			sm := newTestStateMachine(t)
			// set the validators
			if test.validators != nil {
				require.NoError(t, sm.SetValidators(test.validators, &Supply{}))
			}
			// execute the function call
			page, err := sm.GetValidatorsPaginated(test.pageParams, test.filters)
			// validate no error
			require.NoError(t, err)
			// check got vs expected page type
			require.Equal(t, ValidatorsPageName, page.Type)
			// check got vs expected page params
			require.EqualExportedValues(t, test.pageParams, page.PageParams)
			// check got vs expected page result
			for i, got := range *page.Results.(*ValidatorPage) {
				require.Equal(t, test.expectedAddress[i], got.Address)
			}
		})
	}
}

func TestUpdateValidatorStake(t *testing.T) {
	const amount = uint64(100)
	tests := []struct {
		name           string
		detail         string
		preset         *Validator
		update         *Validator
		expectedSupply *Supply
	}{
		{
			name:   "no updates",
			detail: "no updates to the validator",
			preset: &Validator{
				Address:      newTestAddressBytes(t),
				StakedAmount: amount,
				Committees:   []uint64{0, 1},
			},
			update: &Validator{
				Address:      newTestAddressBytes(t),
				StakedAmount: amount,
				Committees:   []uint64{0, 1},
			},
			expectedSupply: &Supply{
				Total:  amount,
				Staked: amount,
				CommitteeStaked: []*Pool{
					{
						Id:     0,
						Amount: amount,
					},
					{
						Id:     1,
						Amount: amount,
					},
				},
			},
		},
		{
			name:   "stake",
			detail: "update validator stake",
			preset: &Validator{
				Address:      newTestAddressBytes(t),
				StakedAmount: amount,
				Committees:   []uint64{0, 1},
			},
			update: &Validator{
				Address:      newTestAddressBytes(t),
				StakedAmount: amount + 1,
				Committees:   []uint64{0, 1},
			},
			expectedSupply: &Supply{
				Total:  amount, // not updated by this function
				Staked: amount + 1,
				CommitteeStaked: []*Pool{
					{
						Id:     0,
						Amount: amount + 1,
					},
					{
						Id:     1,
						Amount: amount + 1,
					},
				},
			},
		},
		{
			name:   "delegated stake",
			detail: "update delegate stake",
			preset: &Validator{
				Address:      newTestAddressBytes(t),
				StakedAmount: amount,
				Committees:   []uint64{0, 1},
				Delegate:     true,
			},
			update: &Validator{
				Address:      newTestAddressBytes(t),
				StakedAmount: amount + 1,
				Committees:   []uint64{0, 1},
				Delegate:     true,
			},
			expectedSupply: &Supply{
				Total:         amount, // not updated by this function
				Staked:        amount + 1,
				DelegatedOnly: amount + 1,
				CommitteeStaked: []*Pool{
					{
						Id:     0,
						Amount: amount + 1,
					},
					{
						Id:     1,
						Amount: amount + 1,
					},
				},
				CommitteeDelegatedOnly: []*Pool{
					{
						Id:     0,
						Amount: amount + 1,
					},
					{
						Id:     1,
						Amount: amount + 1,
					},
				},
			},
		},
		{
			name:   "committees",
			detail: "update validator committees",
			preset: &Validator{
				Address:      newTestAddressBytes(t),
				StakedAmount: amount,
				Committees:   []uint64{0, 1},
			},
			update: &Validator{
				Address:      newTestAddressBytes(t),
				StakedAmount: amount + 1,
				Committees:   []uint64{0, 2},
			},
			expectedSupply: &Supply{
				Total:  amount, // not updated by this function
				Staked: amount + 1,
				CommitteeStaked: []*Pool{
					{
						Id:     0,
						Amount: amount + 1,
					},
					{
						Id:     2,
						Amount: amount + 1,
					},
				},
			},
		},
		{
			name:   "delegated committees",
			detail: "update delegate committees",
			preset: &Validator{
				Address:      newTestAddressBytes(t),
				StakedAmount: amount,
				Committees:   []uint64{0, 1},
				Delegate:     true,
			},
			update: &Validator{
				Address:      newTestAddressBytes(t),
				StakedAmount: amount + 1,
				Committees:   []uint64{0, 2},
				Delegate:     true,
			},
			expectedSupply: &Supply{
				Total:         amount, // not updated by this function
				Staked:        amount + 1,
				DelegatedOnly: amount + 1,
				CommitteeStaked: []*Pool{
					{
						Id:     0,
						Amount: amount + 1,
					},
					{
						Id:     2,
						Amount: amount + 1,
					},
				},
				CommitteeDelegatedOnly: []*Pool{
					{
						Id:     0,
						Amount: amount + 1,
					},
					{
						Id:     2,
						Amount: amount + 1,
					},
				},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// create a test state machine
			sm := newTestStateMachine(t)
			// set the validators
			if test.preset != nil {
				supply := &Supply{}
				// set the validator
				require.NoError(t, sm.SetValidators([]*Validator{test.preset}, supply))
				// update the supply in state
				require.NoError(t, sm.SetSupply(supply))
			}
			// execute the function call
			require.NoError(t, sm.UpdateValidatorStake(test.preset, test.update.Committees, test.update.StakedAmount-test.preset.StakedAmount))
			// get the validator
			got, err := sm.GetValidator(crypto.NewAddress(test.preset.Address))
			require.NoError(t, err)
			// check got vs expected
			require.EqualExportedValues(t, test.update, got)
			// validate committee/delegate membership
			for _, cId := range test.update.Committees {
				require.True(t, validatorInCommitteeIndex(t, sm, cId, test.update.Delegate, test.update.Address))
			}
			// get the supply
			supply, err := sm.GetSupply()
			require.NoError(t, err)
			// validate supply update
			require.EqualExportedValues(t, test.expectedSupply, supply)
		})
	}
}

func TestDeleteValidator(t *testing.T) {
	const amount = uint64(100)
	tests := []struct {
		name           string
		detail         string
		preset         *Validator
		expectedSupply *Supply
	}{
		{
			name:   "delete paused validator",
			detail: "delete validator with 1 committee",
			preset: &Validator{
				Address:         newTestAddressBytes(t),
				StakedAmount:    amount,
				Committees:      []uint64{0},
				MaxPausedHeight: 10,
			},
			expectedSupply: &Supply{
				Total: amount,
			},
		}, {
			name:   "delete validator multi committee",
			detail: "delete validator with multiple committees",
			preset: &Validator{
				Address:      newTestAddressBytes(t),
				StakedAmount: amount,
				Committees:   []uint64{0, 1, 2},
			},
			expectedSupply: &Supply{
				Total: amount,
			},
		},
		{
			name:   "delete delegate",
			detail: "delete delegate with 1 committee",
			preset: &Validator{
				Address:      newTestAddressBytes(t),
				StakedAmount: amount,
				Committees:   []uint64{0, 1, 2},
				Delegate:     true,
			},
			expectedSupply: &Supply{
				Total: amount,
			},
		},
		{
			name:   "delete delegate multi committee",
			detail: "delete delegate with multiple committees",
			preset: &Validator{
				Address:      newTestAddressBytes(t),
				StakedAmount: amount,
				Committees:   []uint64{0, 1, 2},
				Delegate:     true,
			},
			expectedSupply: &Supply{
				Total: amount,
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// create a test state machine
			sm := newTestStateMachine(t)
			// set the validators
			if test.preset != nil {
				supply := &Supply{}
				// set the validator
				require.NoError(t, sm.SetValidators([]*Validator{test.preset}, supply))
				// update the supply in state
				require.NoError(t, sm.SetSupply(supply))
			}
			// execute the function call
			require.NoError(t, sm.DeleteValidator(test.preset))
			// get the validator
			_, err := sm.GetValidator(crypto.NewAddress(test.preset.Address))
			require.ErrorContains(t, err, "validator does not exist")
			if test.preset.MaxPausedHeight != 0 {
				key := KeyForPaused(test.preset.MaxPausedHeight, crypto.NewAddress(test.preset.Address))
				value, err := sm.Get(key)
				require.NoError(t, err)
				require.Nil(t, value)
			}
			// validate committee/delegate non-membership
			for _, cId := range test.preset.Committees {
				require.False(t, validatorInCommitteeIndex(t, sm, cId, test.preset.Delegate, test.preset.Address))
			}
			// get the supply
			supply, err := sm.GetSupply()
			require.NoError(t, err)
			// validate supply update
			require.EqualExportedValues(t, test.expectedSupply, supply)
		})
	}
}

func TestSetValidatorUnstaking(t *testing.T) {
	tests := []struct {
		name                  string
		detail                string
		preset                *Validator
		finishUnstakingHeight uint64
	}{
		{
			name:   "set unstaking",
			detail: "set a standard validator unstaking",
			preset: &Validator{
				Address:         newTestAddressBytes(t),
				Committees:      nil,
				MaxPausedHeight: 0,
			},
			finishUnstakingHeight: 1,
		},
		{
			name:   "set paused unstaking",
			detail: "set a paused validator unstaking",
			preset: &Validator{
				Address:         newTestAddressBytes(t),
				Committees:      nil,
				MaxPausedHeight: 1,
			},
			finishUnstakingHeight: 1,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// convenience variable for address
			address := crypto.NewAddress(test.preset.Address)
			// create a test state machine
			sm := newTestStateMachine(t)
			// set the validator
			require.NoError(t, sm.SetValidator(test.preset))
			// execute the function call
			require.NoError(t, sm.SetValidatorUnstaking(address, test.preset, test.finishUnstakingHeight))
			// get the validator
			validator, err := sm.GetValidator(address)
			require.NoError(t, err)
			// ensure validator is unpaused
			require.Zero(t, validator.MaxPausedHeight)
			// ensure validator unstaking height is expected
			require.Equal(t, test.finishUnstakingHeight, validator.UnstakingHeight)
			// ensure unstaking key exists
			got, err := sm.Get(KeyForUnstaking(test.finishUnstakingHeight, address))
			require.NoError(t, err)
			require.Len(t, got, 1)
		})
	}
}

func TestDeleteFinishedUnstaking(t *testing.T) {
	tests := []struct {
		name   string
		detail string
		preset *Validator
	}{
		{
			name:   "validator same output/operator",
			detail: "validator with the same output and operator address",
			preset: &Validator{
				Address:      newTestAddressBytes(t),
				StakedAmount: 100,
				Committees:   []uint64{0, 1},
				Output:       newTestAddressBytes(t),
			},
		},
		{
			name:   "validator different output/operator",
			detail: "validator with the different output and operator address",
			preset: &Validator{
				Address:      newTestAddressBytes(t),
				StakedAmount: 100,
				Committees:   []uint64{0, 1},
				Output:       newTestAddressBytes(t, 1),
			},
		},
		{
			name:   "delegate same output/operator",
			detail: "delegate with the same output and operator address",
			preset: &Validator{
				Address:      newTestAddressBytes(t),
				StakedAmount: 100,
				Committees:   []uint64{0, 1},
				Output:       newTestAddressBytes(t),
				Delegate:     true,
			},
		},
		{
			name:   "delegate different output/operator",
			detail: "delegate with the different output and operator address",
			preset: &Validator{
				Address:      newTestAddressBytes(t),
				StakedAmount: 100,
				Committees:   []uint64{0, 1},
				Output:       newTestAddressBytes(t, 1),
				Delegate:     true,
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// convenience variable for address
			address := crypto.NewAddress(test.preset.Address)
			// create a test state machine
			sm := newTestStateMachine(t)
			// convenience variable for supply
			supply := &Supply{}
			// set the validator in state
			require.NoError(t, sm.SetValidators([]*Validator{test.preset}, supply))
			// set the supply in state
			require.NoError(t, sm.SetSupply(supply))
			// set the validator as unstaking
			require.NoError(t, sm.SetValidatorUnstaking(address, test.preset, sm.height))
			// execute the function call
			require.NoError(t, sm.DeleteFinishedUnstaking())
			// get the validator
			_, err := sm.GetValidator(crypto.NewAddress(test.preset.Address))
			// validate the deletion of the validator
			require.ErrorContains(t, err, "validator does not exist")
			// get the output account balance
			balance, err := sm.GetAccountBalance(crypto.NewAddress(test.preset.Output))
			require.NoError(t, err)
			// validate the addition to the account
			require.Equal(t, test.preset.StakedAmount, balance)
			// ensure unstaking key doesn't exist
			got, err := sm.Get(KeyForUnstaking(sm.height, address))
			require.NoError(t, err)
			require.Len(t, got, 0)
		})
	}
}

func TestDeleteFinishedUnstakingClearsStaleMarkers(t *testing.T) {
	sm := newTestStateMachine(t)

	addr := newTestAddress(t)
	nextHeight := sm.Height() + 1
	validator := &Validator{Address: addr.Bytes(), Output: addr.Bytes(), StakedAmount: 100, UnstakingHeight: nextHeight}
	supply := new(Supply)
	require.NoError(t, sm.SetValidators([]*Validator{validator}, supply))
	require.NoError(t, sm.SetSupply(supply))
	staleKeys := [][]byte{KeyForUnstaking(sm.Height(), addr), KeyForUnstaking(sm.Height(), newTestAddress(t, 1))}
	for _, key := range staleKeys {
		require.NoError(t, sm.Set(key, []byte{1}))
	}
	require.NoError(t, sm.DeleteFinishedUnstaking())
	for _, key := range staleKeys {
		value, err := sm.Get(key)
		require.NoError(t, err)
		require.Nil(t, value)
	}
	balance, err := sm.GetAccountBalance(addr)
	require.NoError(t, err)
	require.Zero(t, balance)

	sm.height = nextHeight
	require.NoError(t, sm.DeleteFinishedUnstaking())
	balance, err = sm.GetAccountBalance(addr)
	require.NoError(t, err)
	require.Equal(t, uint64(100), balance)
}

func TestDeleteFinishedUnstakingSkipsMalformedKey(t *testing.T) {
	sm := newTestStateMachine(t)
	sm.height = 2

	// malformed length-prefixed segment under unstaking prefix
	badKey := append(UnstakingPrefix(sm.Height()), 0xff)
	require.NoError(t, sm.Set(badKey, []byte{0x1}))

	require.NoError(t, sm.DeleteFinishedUnstaking())

	got, err := sm.Get(badKey)
	require.NoError(t, err)
	require.Nil(t, got)
}

func TestSetValidatorsPaused(t *testing.T) {
	tests := []struct {
		name    string
		detail  string
		preset  []*Validator
		chainId uint64
		toPause [][]byte
	}{
		{
			name:   "single validator pause",
			detail: "single validator pause",
			preset: []*Validator{{
				Address:    newTestAddressBytes(t),
				Committees: []uint64{1},
			}},
			chainId: 1,
			toPause: [][]byte{newTestAddressBytes(t)},
		},
		{
			name:   "unauthorized validator pause",
			detail: "unauthorized validator pause",
			preset: []*Validator{{
				Address:    newTestAddressBytes(t),
				Committees: []uint64{1},
			}},
			chainId: 2,
			toPause: [][]byte{},
		},
		{
			name:   "multi validator pause",
			detail: "multi validator pause",
			preset: []*Validator{{
				Address:    newTestAddressBytes(t),
				Committees: []uint64{1},
			}, {
				Address:    newTestAddressBytes(t, 1),
				Committees: []uint64{1},
			}},
			chainId: 1,
			toPause: [][]byte{newTestAddressBytes(t), newTestAddressBytes(t, 1)},
		},
		{
			name:   "mixed authorized multi validator pause",
			detail: "mixed authorized multi validator pause",
			preset: []*Validator{{
				Address:    newTestAddressBytes(t),
				Committees: []uint64{1},
			}, {
				Address:    newTestAddressBytes(t, 1),
				Committees: []uint64{2},
			}},
			chainId: 1,
			toPause: [][]byte{newTestAddressBytes(t)},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// create a state machine instance with default parameters
			sm := newTestStateMachine(t)
			// preset the validator
			if test.preset != nil {
				supply := &Supply{}
				require.NoError(t, sm.SetValidators(test.preset, supply))
				require.NoError(t, sm.SetSupply(supply))
			}
			// execute the function call
			sm.SetValidatorsPaused(test.chainId, test.toPause)
			for _, validator := range test.toPause {
				paused := crypto.NewAddress(validator)
				// validate the unstaking of the validator object
				val, e := sm.GetValidator(paused)
				require.NoError(t, e)
				// get validator params
				valParams, e := sm.GetParamsVal()
				require.NoError(t, e)
				// calculate the finish unstaking height
				maxPauseBlocks := valParams.MaxPauseBlocks + sm.Height()
				// compare got vs expected
				require.Equal(t, maxPauseBlocks, val.MaxPausedHeight)
				// check for the paused key
				bz, e := sm.Get(KeyForPaused(maxPauseBlocks, paused))
				require.NoError(t, e)
				require.Len(t, bz, 1)
			}
		})
	}
}

func TestSetValidatorsPausedV2SkipsUnauthorizedAndContinues(t *testing.T) {
	sm := newTestStateMachine(t)

	params, err := sm.GetParams()
	require.NoError(t, err)
	params.Consensus.ProtocolVersion = NewProtocolVersion(0, 2)
	require.NoError(t, sm.SetParams(params))

	authorized := newTestAddressBytes(t, 1)
	unauthorized := newTestAddressBytes(t, 2)
	supply := &Supply{}
	require.NoError(t, sm.SetValidators([]*Validator{
		{Address: authorized, Committees: []uint64{1}},
		{Address: unauthorized, Committees: []uint64{2}},
	}, supply))
	require.NoError(t, sm.SetSupply(supply))

	// Unauthorized entry comes first to ensure loop doesn't early-return.
	sm.SetValidatorsPaused(1, [][]byte{unauthorized, authorized})

	valParams, err := sm.GetParamsVal()
	require.NoError(t, err)
	maxPauseHeight := valParams.MaxPauseBlocks + sm.Height()

	authorizedVal, err := sm.GetValidator(crypto.NewAddress(authorized))
	require.NoError(t, err)
	require.Equal(t, maxPauseHeight, authorizedVal.MaxPausedHeight)

	unauthorizedVal, err := sm.GetValidator(crypto.NewAddress(unauthorized))
	require.NoError(t, err)
	require.EqualValues(t, 0, unauthorizedVal.MaxPausedHeight)
}

func TestSetValidatorPausedAndUnpaused(t *testing.T) {
	tests := []struct {
		name           string
		detail         string
		validator      *Validator
		maxPauseHeight uint64
	}{
		{
			name:           "pause height 1",
			detail:         "this function creates a validator object and a key for the validator under the unstaking prefix",
			validator:      &Validator{Address: newTestAddressBytes(t)},
			maxPauseHeight: 1,
		},
		{
			name:           "pause height 100",
			detail:         "this function creates a validator object and a key for the validator under the unstaking prefix",
			validator:      &Validator{Address: newTestAddressBytes(t)},
			maxPauseHeight: 100,
		},
		{
			name:           "pause height max",
			detail:         "this function creates a validator object and a key for the validator under the unstaking prefix",
			validator:      &Validator{Address: newTestAddressBytes(t)},
			maxPauseHeight: math.MaxUint64,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			address := crypto.NewAddress(test.validator.Address)
			// create a state machine instance with default parameters
			sm := newTestStateMachine(t)
			// execute the function 1
			require.NoError(t, sm.SetValidatorPaused(address, test.validator, test.maxPauseHeight))
			// validate the pause of the validator object
			val, e := sm.GetValidator(address)
			require.NoError(t, e)
			// compare got vs expected
			require.Equal(t, test.maxPauseHeight, val.MaxPausedHeight)
			// check for the paused key
			bz, e := sm.Get(KeyForPaused(test.maxPauseHeight, address))
			require.NoError(t, e)
			require.Len(t, bz, 1)
			// execute the function 2
			require.NoError(t, sm.SetValidatorUnpaused(address, test.validator))
			// validate the un-pause of the validator object
			val, e = sm.GetValidator(address)
			require.NoError(t, e)
			// compare got vs expected
			require.Zero(t, val.MaxPausedHeight)
			// validate no paused key
			bz, e = sm.Get(KeyForPaused(test.maxPauseHeight, address))
			require.NoError(t, e)
			require.Len(t, bz, 0)
		})
	}
}

func TestSetValidatorsOverflow(t *testing.T) {
	tests := []struct {
		name   string
		supply *Supply
		val    *Validator
	}{
		{
			name:   "total overflow",
			supply: &Supply{Total: math.MaxUint64},
			val: &Validator{
				Address:      newTestAddressBytes(t),
				PublicKey:    newTestPublicKeyBytes(t),
				StakedAmount: 1,
				Committees:   []uint64{lib.CanopyChainId},
			},
		},
		{
			name:   "staked overflow",
			supply: &Supply{Staked: math.MaxUint64},
			val: &Validator{
				Address:      newTestAddressBytes(t, 1),
				PublicKey:    newTestPublicKeyBytes(t),
				StakedAmount: 1,
				Committees:   []uint64{lib.CanopyChainId},
			},
		},
		{
			name:   "delegated overflow",
			supply: &Supply{DelegatedOnly: math.MaxUint64},
			val: &Validator{
				Address:      newTestAddressBytes(t, 2),
				PublicKey:    newTestPublicKeyBytes(t),
				StakedAmount: 1,
				Delegate:     true,
				Committees:   []uint64{lib.CanopyChainId},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sm := newTestStateMachine(t)
			err := sm.SetValidators([]*Validator{test.val}, test.supply)
			require.Error(t, err)

			exists, e := sm.GetValidatorExists(crypto.NewAddressFromBytes(test.val.Address))
			require.NoError(t, e)
			require.False(t, exists)
		})
	}
}

func TestGetAuthorizedSignersForValidator(t *testing.T) {
	tests := []struct {
		name     string
		detail   string
		preset   *Validator
		address  []byte
		expected [][]byte
		error    string
	}{
		{
			name:    "validator doesn't exist",
			detail:  "the operation fails because the validator doesn't exist",
			address: newTestAddressBytes(t),
			expected: [][]byte{
				newTestAddressBytes(t),
			},
			error: "validator does not exist",
		}, {
			name:    "custodial",
			detail:  "same output and operator",
			address: newTestAddressBytes(t),
			preset: &Validator{
				Address: newTestAddressBytes(t),
				Output:  newTestAddressBytes(t),
			},
			expected: [][]byte{
				newTestAddressBytes(t),
			},
		},
		{
			name:    "non-custodial",
			detail:  "different output and operator",
			address: newTestAddressBytes(t),
			preset: &Validator{
				Address: newTestAddressBytes(t),
				Output:  newTestAddressBytes(t, 1),
			},
			expected: [][]byte{
				newTestAddressBytes(t), newTestAddressBytes(t, 1),
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// create a state machine instance with default parameters
			sm := newTestStateMachine(t)
			// preset the validator
			if test.preset != nil {
				require.NoError(t, sm.SetValidator(test.preset))
			}
			// execute the function call
			got, err := sm.GetAuthorizedSignersForValidator(test.address)
			// validate the expected error
			require.Equal(t, test.error != "", err != nil, err)
			if err != nil {
				require.ErrorContains(t, err, test.error)
				return
			}
			// compare got vs expected
			require.Equal(t, test.expected, got)
		})
	}
}
