package fsm

import (
	"encoding/json"
	"testing"

	"github.com/canopy-network/canopy/lib"
	"github.com/canopy-network/canopy/lib/crypto"
	"github.com/stretchr/testify/require"
)

func TestRotateQuantumOperator(t *testing.T) {
	for _, delegate := range []bool{false, true} {
		name := "validator"
		if delegate {
			name = "delegate"
		}
		t.Run(name, func(t *testing.T) {
			sm := newTestStateMachine(t)
			old := newTestKeyGroup(t)
			output := newTestAddress(t, 1)
			migrated, err := crypto.NewFNDSA1024PrivateKey()
			require.NoError(t, err)
			newAddr := migrated.PublicKey().Address()
			record := &Validator{Address: old.Address.Bytes(), PublicKey: old.PublicKey.Bytes(), NetAddress: "tcp://localhost", StakedAmount: 1000, Committees: []uint64{1}, Output: output.Bytes(), Delegate: delegate}
			if delegate {
				record.NetAddress = ""
			}
			supply := new(Supply)
			require.NoError(t, sm.SetValidators([]*Validator{record}, supply))
			require.NoError(t, sm.SetSupply(supply))
			tx, e := NewEditStakeTx(old.PrivateKey, old.Address, output, record.NetAddress, record.Committees, 1000, sm.Config.NetworkID, sm.Config.ChainId, 1, sm.Height(), true, "", migrated.PublicKey().Bytes())
			require.NoError(t, e)
			payload, e := sm.CheckMessage(tx.(*lib.Transaction).Msg)
			require.NoError(t, e)
			edit := payload.(*MessageEditStake)
			wire, err := json.Marshal(edit)
			require.NoError(t, err)
			var decoded MessageEditStake
			require.NoError(t, json.Unmarshal(wire, &decoded))
			require.Equal(t, edit.OperatorPub, decoded.OperatorPub)
			edit.Signer = old.Address.Bytes()
			require.Error(t, sm.HandleMessageEditStake(edit))
			params, e := sm.GetParamsCons()
			require.NoError(t, e)
			params.ProtocolVersion = NewProtocolVersion(sm.Height(), QuantumOperatorVersion)
			require.NoError(t, sm.SetParamsCons(params))
			edit.Signer = output.Bytes()
			require.Error(t, sm.HandleMessageEditStake(edit))
			edit.Signer = old.Address.Bytes()
			edit.OperatorPub[0] ^= 1
			require.Error(t, sm.HandleMessageEditStake(edit))
			edit.OperatorPub[0] ^= 1
			require.NoError(t, sm.HandleMessageEditStake(edit))
			_, e = sm.GetValidator(old.Address)
			require.Error(t, e)
			v, e := sm.GetValidator(newAddr)
			require.NoError(t, e)
			require.Equal(t, record.Output, v.Output)
			require.Equal(t, record.StakedAmount, v.StakedAmount)
			require.Equal(t, migrated.PublicKey().Bytes(), v.PublicKey)
			after, e := sm.GetSupply()
			require.NoError(t, e)
			require.EqualExportedValues(t, supply, after)
			signers, e := sm.GetAuthorizedSignersForValidator(newAddr.Bytes())
			require.NoError(t, e)
			require.Equal(t, [][]byte{newAddr.Bytes(), output.Bytes()}, signers)
			edit.Address, edit.Signer = newAddr.Bytes(), newAddr.Bytes()
			require.Error(t, sm.HandleMessageEditStake(edit))
			if !delegate {
				set, e := sm.GetCommitteeMembers(1)
				require.NoError(t, e)
				require.True(t, set.ValidatorSet.IndividualSignatures)
				require.Equal(t, v.PublicKey, set.ValidatorSet.ValidatorSet[0].PublicKey)
			}
		})
	}
}
