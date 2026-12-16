package fsm

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"github.com/canopy-network/canopy/lib"
	"github.com/canopy-network/canopy/lib/crypto"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	ethCrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"math"
	"math/big"
	"sort"
	"testing"
	"time"
)

func TestApplyTransaction(t *testing.T) {
	const amount = uint64(100)
	// predefine a keygroup for signing the transaction
	kg := newTestKeyGroup(t)
	// predefine a send-transaction to insert into the block
	sendTx, e := NewSendTransaction(kg.PrivateKey, newTestAddress(t), amount-1, 1, 1, 1, 1, "")
	require.NoError(t, e)
	tests := []struct {
		name          string
		detail        string
		transaction   lib.TransactionI
		presetSender  uint64
		lastBlockTime time.Time
		expected      *lib.TxResult
		error         string
	}{
		{
			name:          "deduct fee fails",
			detail:        "failure on fee deduction",
			lastBlockTime: time.Now(),
			transaction:   sendTx,
			expected:      &lib.TxResult{},
			error:         "insufficient funds",
		},
		{
			name:          "handle message fails",
			detail:        "failure on send",
			lastBlockTime: time.Now(),
			presetSender:  amount - 1,
			transaction:   sendTx,
			expected:      &lib.TxResult{},
			error:         "insufficient funds",
		},
		{
			name:          "valid send tx",
			detail:        "happy path of the transaction being applied",
			lastBlockTime: time.Now(),
			presetSender:  amount,
			transaction:   sendTx,
			expected: &lib.TxResult{
				Sender:      newTestAddressBytes(t),
				Recipient:   newTestAddressBytes(t),
				MessageType: "send",
				Height:      2,
				Index:       0,
				Transaction: sendTx.(*lib.Transaction),
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// create a state machine instance with default parameters
			sm := newTestStateMachine(t)
			// convenience variable for store
			s := sm.store.(lib.StoreI)
			// convert the transaction to bytes
			tx, err := lib.Marshal(test.transaction)
			require.NoError(t, err)
			// set transaction hash in the expected object
			if test.expected != nil {
				test.expected.TxHash = crypto.HashString(tx)
			}
			// preset the state limit for send fee
			require.NoError(t, sm.UpdateParam("fee", ParamSendFee, &lib.UInt64Wrapper{Value: 1}))
			// preset tokens to the sender account (for the fee)
			require.NoError(t, sm.AccountAdd(newTestAddress(t), test.presetSender))
			// preset last block for timestamp verification
			require.NoError(t, s.IndexBlock(&lib.BlockResult{
				BlockHeader: &lib.BlockHeader{
					Height: 1,
					Hash:   crypto.Hash([]byte("block_hash")),
					Time:   uint64(test.lastBlockTime.UnixMicro()),
				},
			}))
			// execute the function call
			got, _, err := sm.ApplyTransaction(0, tx, test.expected.TxHash, nil)
			// validate the expected error
			require.Equal(t, test.error != "", err != nil, err)
			if err != nil {
				require.ErrorContains(t, err, test.error)
				return
			}
			// compare got vs expected
			require.EqualExportedValues(t, test.expected, got)
		})
	}
}

func TestApplyTransaction_FaucetSendNeverFails(t *testing.T) {
	const (
		amount = uint64(100)
		fee    = uint64(1)
	)
	kg := newTestKeyGroup(t)
	// Ensure recipient differs from sender so we can assert net sender balance post-send.
	to := newTestAddress(t, 1)
	sendTx, err := NewSendTransaction(kg.PrivateKey, to, amount-1, 1, 1, fee, 1, "")
	require.NoError(t, err)

	sm := newTestStateMachine(t)
	s := sm.store.(lib.StoreI)

	// Enable faucet mode for the sender.
	sm.Config.StateMachineConfig.FaucetAddress = kg.Address.String()

	// Preset state fee (consistent with other tests).
	require.NoError(t, sm.UpdateParam("fee", ParamSendFee, &lib.UInt64Wrapper{Value: fee}))

	// Preset last block for timestamp verification.
	require.NoError(t, s.IndexBlock(&lib.BlockResult{
		BlockHeader: &lib.BlockHeader{
			Height: 1,
			Hash:   crypto.Hash([]byte("block_hash")),
			Time:   uint64(time.Now().UnixMicro()),
		},
	}))

	txBytes, err := lib.Marshal(sendTx)
	require.NoError(t, err)
	txHash := crypto.HashString(txBytes)

	// No preset sender funds. Without faucet mode this would fail (fee + amount).
	_, _, applyErr := sm.ApplyTransaction(0, txBytes, txHash, nil)
	require.NoError(t, applyErr)

	// Faucet sender ends at 0 (minted just enough to cover fee+amount, then spent it).
	balSender, err := sm.GetAccountBalance(kg.Address)
	require.NoError(t, err)
	require.Equal(t, uint64(0), balSender)

	// Recipient received the transfer.
	balRecipient, err := sm.GetAccountBalance(to)
	require.NoError(t, err)
	require.Equal(t, amount-1, balRecipient)

	// Fee went to the chain's reward pool.
	rewardPoolBal, err := sm.GetPoolBalance(sm.Config.ChainId)
	require.NoError(t, err)
	require.Equal(t, fee, rewardPoolBal)

	// Total supply increased by the dynamically minted amount (fee + amount sent).
	sup, err := sm.GetSupply()
	require.NoError(t, err)
	require.Equal(t, fee+(amount-1), sup.Total)
}

func TestApplyTransactionVestingSend(t *testing.T) {
	const (
		amount             = uint64(10)
		vestingStartHeight = uint64(4)
		vestingCliffHeight = uint64(8)
		vestingEndHeight   = uint64(14)
		fee                = uint64(1)
	)
	kg := newTestKeyGroup(t)
	to := newTestAddress(t, 1)
	sendTx, err := NewSendTransactionWithVesting(
		kg.PrivateKey, to, amount,
		vestingStartHeight, vestingCliffHeight, vestingEndHeight,
		1, 1, fee, 1, "",
	)
	require.NoError(t, err)

	sm := newTestStateMachine(t)
	s := sm.store.(lib.StoreI)
	sm.height = vestingStartHeight
	require.NoError(t, sm.UpdateParam("fee", ParamSendFee, &lib.UInt64Wrapper{Value: fee}))
	require.NoError(t, sm.AccountAdd(kg.Address, amount+fee))
	require.NoError(t, s.IndexBlock(&lib.BlockResult{
		BlockHeader: &lib.BlockHeader{
			Height: 1,
			Hash:   crypto.Hash([]byte("block_hash")),
			Time:   uint64(time.Now().UnixMicro()),
		},
	}))

	txBytes, err := lib.Marshal(sendTx)
	require.NoError(t, err)
	txHash := crypto.HashString(txBytes)

	got, _, err := sm.ApplyTransaction(0, txBytes, txHash, nil)
	require.NoError(t, err)
	require.Equal(t, vestingStartHeight, got.Height)
	require.Equal(t, txHash, got.TxHash)

	recipient, err := sm.GetAccount(to)
	require.NoError(t, err)
	require.Equal(t, amount, recipient.Amount)
	require.Equal(t, amount, recipient.VestingAmount)
	require.Equal(t, vestingStartHeight, recipient.VestingStartHeight)
	require.Equal(t, vestingCliffHeight, recipient.VestingCliffHeight)
	require.Equal(t, vestingEndHeight, recipient.VestingEndHeight)
	require.Zero(t, sm.AccountSpendableAmount(recipient))

	senderBal, err := sm.GetAccountBalance(kg.Address)
	require.NoError(t, err)
	require.Zero(t, senderBal)
}

func TestCheckTx(t *testing.T) {
	const amount = uint64(100)
	// predefine a keygroup for signing the transaction
	kg := newTestKeyGroup(t)
	// predefine a send-transaction to insert into the block
	sendTx, e := NewSendTransaction(kg.PrivateKey, newTestAddress(t), amount-1, 1, 1, 1, 1, "")
	require.NoError(t, e)
	cloneTx := func(t *testing.T, tx lib.TransactionI) *lib.Transaction {
		t.Helper()
		txBytes, err := lib.Marshal(tx)
		require.NoError(t, err)
		out := new(lib.Transaction)
		require.NoError(t, lib.Unmarshal(txBytes, out))
		return out
	}
	// convert the object to bytes
	tx, e := lib.Marshal(sendTx)
	require.NoError(t, e)
	// define a version with a bad height
	sendTxBadHeight := cloneTx(t, sendTx)
	sendTxBadHeight.CreatedHeight = 4320 + 3
	require.NoError(t, sendTxBadHeight.Sign(kg.PrivateKey))
	// convert the object to bytes
	txBadHeight, e := lib.Marshal(sendTxBadHeight)
	require.NoError(t, e)
	// define a version with a bad fee (below state limit)
	sendTxBadFee := cloneTx(t, sendTx)
	sendTxBadFee.CreatedHeight = 4320
	sendTxBadFee.Fee = 0
	require.NoError(t, sendTxBadFee.Sign(kg.PrivateKey))
	// convert the object to bytes
	txBadFee, e := lib.Marshal(sendTxBadFee)
	require.NoError(t, e)
	// define a version without a bad signature
	sendTxBadSig := cloneTx(t, sendTx)
	sendTxBadSig.Signature.Signature = []byte("bad sig")
	// convert the object to bytes
	txBadSig, e := lib.Marshal(sendTxBadSig)
	require.NoError(t, e)
	// define a version with both a bad height and signature
	sendTxBadHeightAndSig := cloneTx(t, sendTxBadHeight)
	sendTxBadHeightAndSig.Signature.Signature = []byte("bad sig")
	txBadHeightAndSig, e := lib.Marshal(sendTxBadHeightAndSig)
	require.NoError(t, e)
	// define test cases
	tests := []struct {
		name         string
		detail       string
		tx           []byte
		presetSender uint64
		expected     *CheckTxResult
		error        string
	}{
		{
			name:   "unmarshal fails",
			detail: "failure on converting the bytes to a tx object",
			tx:     []byte("not a proto msg"),
			error:  "unmarshal",
		},
		{
			name:   "tx.check() fails",
			detail: "failure on stateless transaction checking",
			error:  "message is empty",
		},
		{
			name:   "tx height fails",
			detail: "failure on transaction height",
			tx:     txBadHeight,
			error:  "invalid tx height",
		},
		{
			name:   "tx replay validation precedes signature validation",
			detail: "failure on transaction height before signature verification",
			tx:     txBadHeightAndSig,
			error:  "invalid tx height",
		},
		{
			name:   "tx signature verification fails",
			detail: "failure on transaction signature verification",
			tx:     txBadSig,
			error:  "invalid signature",
		},
		{
			name:   "tx fee check fails",
			detail: "failure on transaction fee checking",
			tx:     txBadFee,
			error:  "below state limit",
		},
		{
			name:   "passes check tx",
			detail: "the happy path of check tx",
			tx:     tx,
			expected: &CheckTxResult{
				tx: sendTx.(*lib.Transaction),
				msg: &MessageSend{
					FromAddress: newTestAddressBytes(t),
					ToAddress:   newTestAddressBytes(t),
					Amount:      amount,
				},
				sender: newTestAddress(t),
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// create a state machine instance with default parameters
			sm := newTestStateMachine(t)
			// preset the state limit for send fee
			require.NoError(t, sm.UpdateParam("fee", ParamSendFee, &lib.UInt64Wrapper{Value: 1}))
			// preset tokens to the sender account (for the fee)
			require.NoError(t, sm.AccountAdd(newTestAddress(t), test.presetSender))
			// execute the function call
			got, err := sm.CheckTx(test.tx, crypto.HashString(test.tx), nil)
			// validate the expected error
			require.Equal(t, test.error != "", err != nil, err)
			if err != nil {
				require.ErrorContains(t, err, test.error)
				return
			}
			// compare got vs expected
			require.EqualExportedValues(t, test.expected, got)
		})
	}
}

func TestCheckTxRejectsRestrictedSignerForAnyMessage(t *testing.T) {
	sm := newTestStateMachine(t)
	restrictedTxCount := prometheus.NewGauge(prometheus.GaugeOpts{})
	sm.Metrics = &lib.Metrics{FSMMetrics: lib.FSMMetrics{
		CheckTxDecodeTime:    prometheus.NewHistogram(prometheus.HistogramOpts{}),
		CheckTxReplayTime:    prometheus.NewHistogram(prometheus.HistogramOpts{}),
		CheckTxMessageTime:   prometheus.NewHistogram(prometheus.HistogramOpts{}),
		CheckTxSignatureTime: prometheus.NewHistogram(prometheus.HistogramOpts{}),
		RestrictedTxCount:    restrictedTxCount,
	}}
	kg := newTestKeyGroup(t)
	sm.Config.RestrictedAddresses = []string{kg.Address.String()}
	sm.SetProposalVoteConfig(ProposalApproveList)
	require.NoError(t, sm.UpdateParam("fee", ParamStakeFee, &lib.UInt64Wrapper{Value: 1}))
	tx, err := NewStakeTx(kg.PrivateKey, kg.PublicKey.Bytes(), newTestAddress(t, 1), "", []uint64{1}, 1, 1, 1, 1, sm.Height(), true, false, "")
	require.NoError(t, err)
	bz, err := lib.Marshal(tx)
	require.NoError(t, err)
	_, errI := sm.CheckTx(bz, "", nil)
	require.ErrorContains(t, errI, "restricted address")
	metric := new(dto.Metric)
	require.NoError(t, restrictedTxCount.Write(metric))
	require.Equal(t, float64(1), metric.GetGauge().GetValue())
}

func TestBeginBlockResetsRestrictedTxCount(t *testing.T) {
	sm := newTestStateMachine(t)
	sm.height = 1
	restrictedTxCount := prometheus.NewGauge(prometheus.GaugeOpts{})
	restrictedTxCount.Set(2)
	sm.Metrics = &lib.Metrics{FSMMetrics: lib.FSMMetrics{RestrictedTxCount: restrictedTxCount}}

	_, err := sm.BeginBlock()
	require.NoError(t, err)
	metric := new(dto.Metric)
	require.NoError(t, restrictedTxCount.Write(metric))
	require.Zero(t, metric.GetGauge().GetValue())
}

func TestCheckTxAcceptsSerializedMultiBLSSigner(t *testing.T) {
	sm := newTestStateMachine(t)
	require.NoError(t, sm.UpdateParam("fee", ParamSendFee, &lib.UInt64Wrapper{Value: 1}))
	address, recipient, _, txBytes := newAlternateMultisigSendTransactions(t, sm)

	got, err := sm.CheckTx(txBytes, crypto.HashString(txBytes), nil)
	require.NoError(t, err)
	require.Equal(t, address.Bytes(), got.sender.Bytes())
	gotMsg, ok := got.msg.(*MessageSend)
	require.True(t, ok)
	require.Equal(t, recipient.Bytes(), gotMsg.ToAddress)
}

func TestApplyTransactionsRejectsAlternateFNDSAMultisig(t *testing.T) {
	sm := newTestStateMachine(t)
	require.NoError(t, sm.UpdateParam("fee", ParamSendFee, &lib.UInt64Wrapper{Value: 1}))
	var signers []*crypto.KeyGroup
	for range 3 {
		key, err := crypto.NewFNDSA1024PrivateKey()
		require.NoError(t, err)
		signers = append(signers, crypto.NewKeyGroup(key))
	}
	address, _, ab, ac := newAlternateMultisigSendTransactions(t, sm, signers...)
	require.NoError(t, sm.AccountAdd(address, 20))
	results := new(lib.ApplyBlockResults)
	require.NoError(t, sm.ApplyTransactions(context.Background(), [][]byte{ab, ac}, results, true))
	require.Len(t, results.Results, 1)
	require.Len(t, results.Failed, 1)
	require.ErrorContains(t, results.Failed[0].Error, "is a duplicate")
}

func TestApplyTransactionsRejectsAlternateMultisigSignerSubsets(t *testing.T) {
	t.Run("mempool selection records the alternate envelope as failed", func(t *testing.T) {
		sm := newTestStateMachine(t)
		require.NoError(t, sm.UpdateParam("fee", ParamSendFee, &lib.UInt64Wrapper{Value: 1}))
		address, _, txAB, txAC := newAlternateMultisigSendTransactions(t, sm)
		require.NoError(t, sm.AccountAdd(address, 20))

		results := new(lib.ApplyBlockResults)
		require.NoError(t, sm.ApplyTransactions(context.Background(), [][]byte{txAB, txAC}, results, true))
		require.Len(t, results.Results, 1)
		require.Len(t, results.Failed, 1)
		require.ErrorContains(t, results.Failed[0].Error, "is a duplicate")
	})

	t.Run("block validation rejects the alternate envelope", func(t *testing.T) {
		sm := newTestStateMachine(t)
		require.NoError(t, sm.UpdateParam("fee", ParamSendFee, &lib.UInt64Wrapper{Value: 1}))
		address, _, txAB, txAC := newAlternateMultisigSendTransactions(t, sm)
		require.NoError(t, sm.AccountAdd(address, 20))

		err := sm.ApplyTransactions(context.Background(), [][]byte{txAB, txAC}, new(lib.ApplyBlockResults), false)
		require.ErrorContains(t, err, "is a duplicate")
	})
}

func TestCheckTxRejectsIndexedMultisigIntentWithAlternateSignerSubset(t *testing.T) {
	sm := newTestStateMachine(t)
	require.NoError(t, sm.UpdateParam("fee", ParamSendFee, &lib.UInt64Wrapper{Value: 1}))
	address, recipient, txABBytes, txACBytes := newAlternateMultisigSendTransactions(t, sm)
	require.NotEqual(t, crypto.Hash(txABBytes), crypto.Hash(txACBytes))

	txAB := new(lib.Transaction)
	require.NoError(t, lib.Unmarshal(txABBytes, txAB))
	require.NoError(t, sm.store.(lib.StoreI).IndexTx(&lib.TxResult{
		Sender:      address.Bytes(),
		Recipient:   recipient.Bytes(),
		MessageType: MessageSendName,
		Height:      sm.Height() - 1,
		Index:       0,
		Transaction: txAB,
		TxHash:      crypto.HashString(txABBytes),
	}))

	_, err := sm.CheckTx(txACBytes, crypto.HashString(txACBytes), nil)
	require.ErrorContains(t, err, "is a duplicate")
}

func newAlternateMultisigSendTransactions(
	t *testing.T,
	sm StateMachine,
	signers ...*crypto.KeyGroup,
) (address, recipient crypto.AddressI, txAB, txAC []byte) {
	t.Helper()
	if len(signers) == 0 {
		signers = newTestKeyGroups(t, 3)
	}
	sort.Slice(signers, func(i, j int) bool {
		return bytes.Compare(signers[i].PublicKey.Bytes(), signers[j].PublicKey.Bytes()) < 0
	})
	keys := make([][]byte, len(signers))
	for i, signer := range signers {
		keys[i] = signer.PublicKey.Bytes()
	}
	encoded, err := proto.Marshal(&crypto.MultiPublicKey{PublicKeys: keys, Threshold: 2, Bitmap: []byte{0}})
	require.NoError(t, err)
	pub, err := crypto.NewPublicKeyFromBytes(encoded)
	require.NoError(t, err)
	accountKey := pub.(crypto.MultiPublicKeyI)
	address = accountKey.Address()
	recipient = newTestAddress(t, 4)
	msg := &MessageSend{
		FromAddress: address.Bytes(),
		ToAddress:   recipient.Bytes(),
		Amount:      5,
	}
	anyMsg, err := lib.NewAny(msg)
	require.NoError(t, err)
	base := &lib.Transaction{
		MessageType:   msg.Name(),
		Msg:           anyMsg,
		CreatedHeight: sm.Height(),
		Time:          uint64(time.Now().UnixMicro()),
		Fee:           1,
		NetworkId:     uint64(sm.NetworkID),
		ChainId:       sm.Config.ChainId,
	}
	signBytes, err := base.GetSignBytes()
	require.NoError(t, err)

	makeEnvelope := func(indices ...int) []byte {
		multiKey := accountKey.Copy()
		for _, index := range indices {
			require.NoError(t, multiKey.AddSigner(signers[index].PrivateKey.Sign(signBytes), index))
		}
		aggregate, aggregateErr := multiKey.AggregateSignatures()
		require.NoError(t, aggregateErr)
		tx := proto.Clone(base).(*lib.Transaction)
		tx.Signature = &lib.Signature{PublicKey: multiKey.Bytes(), Signature: aggregate}
		encoded, marshalErr := lib.Marshal(tx)
		require.NoError(t, marshalErr)
		return encoded
	}
	return address, recipient, makeEnvelope(0, 1), makeEnvelope(0, 2)
}

func TestCheckTxRejectsReversedGovernanceRange(t *testing.T) {
	sm := newTestStateMachine(t)
	kg := newTestKeyGroup(t)
	proposalValue, err := lib.NewAny(&lib.UInt64Wrapper{Value: 1})
	require.NoError(t, err)

	tests := []struct {
		name string
		msg  lib.MessageI
	}{
		{
			name: "dao transfer",
			msg: &MessageDAOTransfer{
				Address:     kg.Address.Bytes(),
				Amount:      1,
				StartHeight: math.MaxUint64 - 5,
				EndHeight:   3,
			},
		},
		{
			name: "change parameter",
			msg: &MessageChangeParameter{
				ParameterSpace: ParamSpaceVal,
				ParameterKey:   ParamUnstakingBlocks,
				ParameterValue: proposalValue,
				StartHeight:    math.MaxUint64 - 5,
				EndHeight:      3,
				Signer:         kg.Address.Bytes(),
			},
		},
		{
			name: "change byzantine output",
			msg: &MessageChangeByzantineOutput{
				ValidatorAddress: kg.Address.Bytes(),
				OutputAddress:    kg.Address.Bytes(),
				Signer:           kg.Address.Bytes(),
				StartHeight:      math.MaxUint64 - 5,
				EndHeight:        3,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fee, e := sm.GetFeeForMessageName(tt.msg.Name())
			require.NoError(t, e)
			tx, e := NewTransaction(kg.PrivateKey, tt.msg, uint64(sm.NetworkID), sm.Config.ChainId, fee, sm.Height(), "")
			require.NoError(t, e)
			txBz, e := lib.Marshal(tx)
			require.NoError(t, e)

			_, err = sm.CheckTx(txBz, crypto.HashString(txBz), nil)
			require.Error(t, err)
			require.ErrorContains(t, err, "proposal block range is invalid")
		})
	}
}

func TestCheckTxCreateOrderNilSellerSignerDoesNotPanic(t *testing.T) {
	sm := newTestStateMachine(t)
	s := sm.store.(lib.StoreI)
	kg := newTestKeyGroup(t)

	require.NoError(t, sm.UpdateParam("fee", ParamCreateOrderFee, &lib.UInt64Wrapper{Value: 1}))
	require.NoError(t, s.IndexBlock(&lib.BlockResult{
		BlockHeader: &lib.BlockHeader{
			Height: 1,
			Hash:   crypto.Hash([]byte("block_hash")),
			Time:   uint64(time.Now().UnixMicro()),
		},
	}))

	tx, err := NewTransaction(kg.PrivateKey, &MessageCreateOrder{
		ChainId:              lib.CanopyChainId,
		AmountForSale:        1,
		RequestedAmount:      1,
		SellerReceiveAddress: newTestAddressBytes(t, 1),
		SellersSendAddress:   nil,
	}, 1, lib.CanopyChainId, 1, 2, "")
	require.NoError(t, err)

	txBytes, err := lib.Marshal(tx)
	require.NoError(t, err)

	var checkErr lib.ErrorI
	require.NotPanics(t, func() {
		_, checkErr = sm.CheckTx(txBytes, crypto.HashString(txBytes), nil)
	})
	require.Error(t, checkErr)
	require.ErrorContains(t, checkErr, "address")
}

func TestCheckSignature(t *testing.T) {
	const amount = uint64(100)
	// predefine a keygroup for signing the transaction
	kg := newTestKeyGroup(t)
	// predefine a send message
	msg := &MessageSend{
		FromAddress: newTestAddressBytes(t),
		ToAddress:   newTestAddressBytes(t),
		Amount:      amount,
	}
	// predefine send message with a different signer
	msg2 := &MessageSend{
		FromAddress: newTestAddressBytes(t, 2),
		ToAddress:   newTestAddressBytes(t),
		Amount:      amount,
	}
	// convert the message to 'any' for transaction wrapping
	a, e := lib.NewAny(msg)
	require.NoError(t, e)
	// convert the message to 'any' for transaction wrapping
	a2, e := lib.NewAny(msg2)
	require.NoError(t, e)
	// define a transaction object to sign it
	tx := &lib.Transaction{
		MessageType: msg.Name(),
		Msg:         a,
		Time:        uint64(time.Now().UnixMicro()),
		Fee:         1,
	}
	// define a second transaction object to sign
	tx2 := &lib.Transaction{
		MessageType: msg2.Name(),
		Msg:         a2,
		Time:        uint64(time.Now().UnixMicro()),
		Fee:         1,
	}
	// sign the transaction to use in testing
	require.NoError(t, tx.Sign(kg.PrivateKey))
	// sign the second transaction to use in testing
	require.NoError(t, tx2.Sign(kg.PrivateKey))
	// define test cases
	tests := []struct {
		name           string
		detail         string
		transaction    *lib.Transaction
		msg            lib.MessageI
		expectedSigner crypto.AddressI
		error          string
	}{
		{
			name:   "empty signature",
			detail: "the function call errors due to an empty signature",
			transaction: &lib.Transaction{
				MessageType: msg.Name(),
				Msg:         a,
				Time:        uint64(time.Now().UnixMicro()),
				Fee:         1,
			},
			msg:   msg,
			error: "empty signature",
		},
		{
			name:   "bad public key",
			detail: "the function call errors due to a bad signature public key",
			transaction: &lib.Transaction{
				MessageType: msg.Name(),
				Msg:         a,
				Signature: &lib.Signature{
					PublicKey: newTestAddressBytes(t),
					Signature: crypto.Hash([]byte("some_signature")),
				},
				Time: uint64(time.Now().UnixMicro()),
				Fee:  1,
			},
			msg:   msg,
			error: "public key is invalid",
		},
		{
			name:   "bad signature verification",
			detail: "the function call errors due to a bad signature verification",
			transaction: &lib.Transaction{
				MessageType: msg.Name(),
				Msg:         a,
				Signature: &lib.Signature{
					PublicKey: newTestPublicKeyBytes(t),
					Signature: crypto.Hash([]byte("some_signature")),
				},
				Time: uint64(time.Now().UnixMicro()),
				Fee:  1,
			},
			msg:   msg,
			error: "invalid signature",
		},
		{
			name:        "unauthorized signer",
			detail:      "the function call errors due to an unauthorized signer",
			transaction: tx2,
			msg:         msg2,
			error:       "unauthorized",
		},
		{
			name:           "valid signature",
			detail:         "the function call errors due to an unauthorized signer",
			transaction:    tx,
			msg:            msg,
			expectedSigner: newTestAddress(t),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// create a state machine instance with default parameters
			sm := newTestStateMachine(t)
			authorizedSigners, err := sm.GetAuthorizedSignersFor(test.msg)
			require.NoError(t, err)
			// execute the function call
			signer, err := sm.CheckSignature(test.transaction, authorizedSigners, nil)
			// validate the expected error
			require.Equal(t, test.error != "", err != nil, err)
			if err != nil {
				require.ErrorContains(t, err, test.error)
				return
			}
			// validate got vs expected signer
			require.Equal(t, test.expectedSigner, signer)
		})
	}
}

func TestCheckSignatureRejectsNonCanonicalPublicKey(t *testing.T) {
	key, err := crypto.NewETHSECP256K1PrivateKey()
	require.NoError(t, err)
	tx := &lib.Transaction{Time: 1}
	signBytes, errI := tx.GetSignBytes()
	require.NoError(t, errI)
	tx.Signature = &lib.Signature{
		PublicKey: key.PublicKey().(*crypto.ETHSECP256K1PublicKey).BytesWithPrefix(),
		Signature: key.Sign(signBytes),
	}
	_, errI = (&StateMachine{}).CheckSignature(tx, [][]byte{key.PublicKey().Address().Bytes()}, nil)
	require.ErrorContains(t, errI, "invalid signature")
}

func TestCheckSignatureRejectsThresholdZeroMultisig(t *testing.T) {
	key, err := crypto.NewBLS12381PrivateKey()
	require.NoError(t, err)
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(&crypto.MultiPublicKey{
		PublicKeys: [][]byte{key.PublicKey().Bytes()},
		Bitmap:     []byte{0},
	})
	require.NoError(t, err)
	publicKey, err := crypto.NewMultiBLSFromPublicKey(encoded)
	require.NoError(t, err)
	tx := &lib.Transaction{Time: 1}
	signBytes, errI := tx.GetSignBytes()
	require.NoError(t, errI)
	identitySignature := make([]byte, crypto.BLS12381SignatureSize)
	identitySignature[0] = 0xc0
	require.True(t, publicKey.VerifyBytes(signBytes, identitySignature))
	tx.Signature = &lib.Signature{
		PublicKey: encoded,
		Signature: identitySignature,
	}
	_, errI = (&StateMachine{}).CheckSignature(tx, [][]byte{publicKey.Address().Bytes()}, nil)
	require.ErrorContains(t, errI, "invalid signature")
}

func TestConsensusFNDSAKeyCannotAuthorizeAnAccount(t *testing.T) {
	key, err := crypto.NewFNDSA1024PrivateKey()
	require.NoError(t, err)
	multi, err := crypto.NewConsensusSignatureBundle([][]byte{key.PublicKey().Bytes()})
	require.NoError(t, err)
	tx := &lib.Transaction{Time: 1}
	msg, e := tx.GetSignBytes()
	require.NoError(t, e)
	require.NoError(t, multi.AddSigner(key.Sign(msg), 0))
	bundle, err := multi.AggregateSignatures()
	require.NoError(t, err)
	require.True(t, multi.VerifyBytes(msg, bundle))
	tx.Signature = &lib.Signature{PublicKey: multi.Bytes(), Signature: bundle}
	_, e = (&StateMachine{}).CheckSignature(tx, [][]byte{multi.Address().Bytes()}, nil)
	require.ErrorContains(t, e, "invalid signature")
}

func TestCheckReplay(t *testing.T) {
	tests := []struct {
		name   string
		detail string
		height uint64
		tx     *lib.Transaction
		error  string
	}{
		{
			name:   "bad network id",
			detail: "the network id is incorrect",
			tx: &lib.Transaction{
				NetworkId: 2,
				ChainId:   1,
			},
			error: "wrong network id",
		},
		{
			name:   "bad chain id",
			detail: "the chain id is incorrect",
			tx: &lib.Transaction{
				NetworkId: 1,
				ChainId:   2,
			},
			error: "wrong chain id",
		},
		{
			name:   "before height 2",
			detail: "before height 2 timestamps are ignored",
			tx: &lib.Transaction{
				NetworkId: 1,
				ChainId:   1,
			},
		},
		{
			name:   "above maximum height",
			detail: "above maximum height should fail",
			tx: &lib.Transaction{
				CreatedHeight: 4320 + 3,
				NetworkId:     1,
				ChainId:       1,
			},
			height: 2,
			error:  "invalid tx height",
		},
		{
			name:   "below minimum height",
			detail: "below minimum timestamp should fail",
			tx: &lib.Transaction{
				CreatedHeight: 1,
				NetworkId:     1,
				ChainId:       1,
			},
			height: 4320 + 2,
			error:  "invalid tx height",
		},
		{
			name:   "maximum height",
			detail: "at maximum height should succeed",
			tx: &lib.Transaction{
				CreatedHeight: 122,
				NetworkId:     1,
				ChainId:       1,
			},
			height: 2,
		},
		{
			name:   "minimum time",
			detail: "minimum timestamp should succeed",
			tx: &lib.Transaction{
				CreatedHeight: 2,
				NetworkId:     1,
				ChainId:       1,
			},
			height: 122,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// create a state machine instance with default parameters
			sm := newTestStateMachine(t)
			// set sm height
			sm.height = test.height
			// execute the function call
			err := sm.CheckReplay(test.tx, crypto.HashString([]byte("hash")))
			// validate the expected error
			require.Equal(t, test.error != "", err != nil, err)
			if err != nil {
				require.ErrorContains(t, err, test.error)
				return
			}
		})
	}
}

func TestAccountNonceReplayProtection(t *testing.T) {
	sm := newTestStateMachine(t)
	tx, errI := RLPToCanopyTransactionV2(newTestRawEthereumTxWithNonce(t, 2))
	require.NoError(t, errI)
	require.Equal(t, RLPV2CreatedHeight, tx.CreatedHeight)
	require.NoError(t, sm.UpdateParam("fee", ParamSendFee, &lib.UInt64Wrapper{Value: tx.Fee}))
	publicKey, err := crypto.NewPublicKeyFromBytes(tx.Signature.PublicKey)
	require.NoError(t, err)
	account := &Account{Address: publicKey.Address().Bytes(), Amount: 1_000, Nonce: tx.Nonce + 1}
	require.NoError(t, sm.SetAccount(account))
	txBytes, errI := lib.Marshal(tx)
	require.NoError(t, errI)
	_, errI = sm.CheckTx(txBytes, crypto.HashString(txBytes), nil)
	require.ErrorContains(t, errI, "invalid tx nonce")
	require.Equal(t, lib.CodeInvalidTxNonce, errI.Code())

	// Gaps are valid: nonce 2 may execute while the account floor is 0.
	account.Nonce = 0
	require.NoError(t, sm.SetAccount(account))
	_, _, errI = sm.ApplyTransaction(0, txBytes, crypto.HashString(txBytes), nil)
	require.NoError(t, errI)
	account, errI = sm.GetAccount(publicKey.Address())
	require.NoError(t, errI)
	require.Equal(t, tx.Nonce+1, account.Nonce)

	// Once the floor advances, the same transaction is too old.
	_, errI = sm.CheckTx(txBytes, crypto.HashString(txBytes), nil)
	require.ErrorContains(t, errI, "invalid tx nonce")

	maxTx, errI := RLPToCanopyTransactionV2(newTestRawEthereumTxWithNonce(t, math.MaxUint64))
	require.NoError(t, errI)
	maxTxBytes, errI := lib.Marshal(maxTx)
	require.NoError(t, errI)
	_, errI = sm.CheckTx(maxTxBytes, crypto.HashString(maxTxBytes), nil)
	require.ErrorContains(t, errI, "invalid tx nonce")
}

func TestFailedRLPV2TransactionDoesNotAdvanceNonce(t *testing.T) {
	sm := newTestStateMachine(t)
	tx, errI := RLPToCanopyTransactionV2(newTestRawEthereumTxWithNonce(t, 2))
	require.NoError(t, errI)
	require.NoError(t, sm.UpdateParam("fee", ParamSendFee, &lib.UInt64Wrapper{Value: tx.Fee}))
	publicKey, err := crypto.NewPublicKeyFromBytes(tx.Signature.PublicKey)
	require.NoError(t, err)
	require.NoError(t, sm.SetAccount(&Account{
		Address: publicKey.Address().Bytes(),
		Amount:  tx.Fee,
		Nonce:   1,
	}))
	txBytes, errI := lib.Marshal(tx)
	require.NoError(t, errI)

	results := new(lib.ApplyBlockResults)
	require.NoError(t, sm.ApplyTransactions(context.Background(), [][]byte{txBytes}, results, false))
	require.Empty(t, results.Results)
	require.Len(t, results.Failed, 1)
	require.ErrorContains(t, results.Failed[0].Error, "insufficient funds")

	account, errI := sm.GetAccount(publicKey.Address())
	require.NoError(t, errI)
	require.EqualValues(t, 1, account.Nonce)
	require.Equal(t, tx.Fee, account.Amount)
}

func TestFeeOrderedSameNonceReplacementExecutesOnlyWinner(t *testing.T) {
	sm := newTestStateMachine(t)
	nonce := uint64(3)
	key, err := ethCrypto.GenerateKey()
	require.NoError(t, err)
	lowTx, errI := RLPToCanopyTransactionV2(newTestRawEthereumTxWithKey(t, key, nonce, 10_000_000_000))
	require.NoError(t, errI)
	highTx, errI := RLPToCanopyTransactionV2(newTestRawEthereumTxWithFees(t, key, nonce, 20_000_000_000, 10_000_000_000))
	require.NoError(t, errI)
	require.Greater(t, highTx.Fee, lowTx.Fee)
	require.NoError(t, sm.UpdateParam("fee", ParamSendFee, &lib.UInt64Wrapper{Value: lowTx.Fee}))
	publicKey, err := crypto.NewPublicKeyFromBytes(highTx.Signature.PublicKey)
	require.NoError(t, err)
	require.NoError(t, sm.SetAccount(&Account{Address: publicKey.Address().Bytes(), Amount: highTx.Fee + 1}))
	lowBytes, errI := lib.Marshal(lowTx)
	require.NoError(t, errI)
	highBytes, errI := lib.Marshal(highTx)
	require.NoError(t, errI)

	mempool := lib.NewMempool(lib.DefaultMempoolConfig())
	changed, errI := mempool.AddTransactions(lowBytes, highBytes)
	require.NoError(t, errI)
	require.True(t, changed)
	ordered := mempool.GetTransactions(math.MaxUint64)
	require.Len(t, ordered, 2)
	require.Equal(t, highBytes, ordered[0])

	results := new(lib.ApplyBlockResults)
	require.NoError(t, sm.ApplyTransactions(context.Background(), ordered, results, false))
	require.Len(t, results.Results, 1)
	require.Equal(t, highBytes, results.Txs[0])
	require.Equal(t, highTx.Fee, results.Results[0].Transaction.Fee)
	require.Len(t, results.Failed, 1)
	require.Equal(t, lowBytes, results.Failed[0].GetBytes())
	require.ErrorContains(t, results.Failed[0].Error, "invalid tx nonce")

	account, errI := sm.GetAccount(publicKey.Address())
	require.NoError(t, errI)
	require.Equal(t, nonce+1, account.Nonce)
}

func TestRLPSigningDomainsCannotBeRewrapped(t *testing.T) {
	_, errI := RLPToCanopyTransactionV2(newTestRawEthereumTxLegacy(t))
	require.ErrorContains(t, errI, "expected 1")

	_, errI = RLPToCanopyTransaction(newTestRawEthereumTx(t))
	require.ErrorContains(t, errI, "expected 0")
}

func TestCheckTxAcceptsLegacyRLPBeforeProtocolVersion2(t *testing.T) {
	sm := newTestStateMachine(t)
	tx, errI := RLPToCanopyTransaction(newTestRawEthereumTxLegacy(t))
	require.NoError(t, errI)
	require.NoError(t, sm.UpdateParam("fee", ParamSendFee, &lib.UInt64Wrapper{Value: tx.Fee}))
	publicKey, err := crypto.NewPublicKeyFromBytes(tx.Signature.PublicKey)
	require.NoError(t, err)
	require.NoError(t, sm.SetAccount(&Account{Address: publicKey.Address().Bytes(), Amount: tx.Fee + 1}))
	txBytes, errI := lib.Marshal(tx)
	require.NoError(t, errI)

	_, errI = sm.CheckTx(txBytes, crypto.HashString(txBytes), nil)
	require.NoError(t, errI)
}

func TestCheckTxRejectsLegacyRLPAtProtocolVersion2(t *testing.T) {
	sm := newTestStateMachine(t)
	activateProtocolV2(t, sm)

	rawEthTx := newTestRawEthereumTxLegacy(t)
	legacyTx, errI := RLPToCanopyTransaction(rawEthTx)
	require.NoError(t, errI)
	txBytes, errI := lib.Marshal(legacyTx)
	require.NoError(t, errI)

	_, errI = sm.CheckTx(txBytes, crypto.HashString(txBytes), nil)
	require.ErrorContains(t, errI, "invalid protocol version")
}

func TestCheckTxAcceptsRLPV2BeforeProtocolVersion2(t *testing.T) {
	sm := newTestStateMachine(t)
	sm.height = BlockAcceptanceRange * 2
	tx, errI := RLPToCanopyTransactionV2(newTestRawEthereumTx(t))
	require.NoError(t, errI)
	require.NoError(t, sm.UpdateParam("fee", ParamSendFee, &lib.UInt64Wrapper{Value: tx.Fee}))
	publicKey, err := crypto.NewPublicKeyFromBytes(tx.Signature.PublicKey)
	require.NoError(t, err)
	require.NoError(t, sm.SetAccount(&Account{Address: publicKey.Address().Bytes(), Amount: tx.Fee + 1}))
	txBytes, errI := lib.Marshal(tx)
	require.NoError(t, errI)

	_, errI = sm.CheckTx(txBytes, crypto.HashString(txBytes), nil)
	require.NoError(t, errI)

	// CreatedHeight is canonical wrapper metadata, not an unsigned caller-selected value.
	tx.CreatedHeight++
	txBytes, errI = lib.Marshal(tx)
	require.NoError(t, errI)
	_, errI = sm.CheckTx(txBytes, crypto.HashString(txBytes), nil)
	require.ErrorContains(t, errI, "invalid signature")
}

func TestCheckTxAcceptsLegacyRLPMemoSignedByNonEthereumKeyBeforeProtocolVersion2(t *testing.T) {
	sm := newTestStateMachine(t)
	key, err := crypto.NewBLS12381PrivateKey()
	require.NoError(t, err)
	fee, errI := sm.GetFeeForMessageName((&MessageSend{}).Name())
	require.NoError(t, errI)
	tx, errI := NewSendTransaction(key, key.PublicKey().Address(), 1, 1, 1, fee, 1, RLPIndicator)
	require.NoError(t, errI)
	txBytes, errI := lib.Marshal(tx)
	require.NoError(t, errI)

	_, errI = sm.CheckTx(txBytes, crypto.HashString(txBytes), nil)
	require.NoError(t, errI)
}

func TestCheckTxRejectsRLPV2SignedByNonEthereumKey(t *testing.T) {
	sm := newTestStateMachine(t)

	key, err := crypto.NewBLS12381PrivateKey()
	require.NoError(t, err)
	fee, errI := sm.GetFeeForMessageName((&MessageSend{}).Name())
	require.NoError(t, errI)
	txI, errI := NewSendTransaction(key, key.PublicKey().Address(), 1, 1, 1, fee, 1, "")
	require.NoError(t, errI)

	tx := txI.(*lib.Transaction)
	tx.Memo = RLPV2Indicator
	tx.Nonce = 0
	txBytes, errI := lib.Marshal(tx)
	require.NoError(t, errI)

	_, errI = sm.CheckTx(txBytes, crypto.HashString(txBytes), nil)
	require.ErrorContains(t, errI, "invalid signature")
}

func activateProtocolV2(t *testing.T, sm StateMachine) {
	t.Helper()
	consParams, err := sm.GetParamsCons()
	require.NoError(t, err)
	consParams.ProtocolVersion = NewProtocolVersion(sm.Height(), legacyRLPDisabledProtocolVersion)
	require.NoError(t, sm.SetParamsCons(consParams))
}

func newTestRawEthereumTx(t *testing.T) []byte {
	return newTestRawEthereumTxWithNonce(t, 2)
}

func newTestRawEthereumTxWithNonce(t *testing.T, nonce uint64) []byte {
	t.Helper()
	key, err := ethCrypto.GenerateKey()
	require.NoError(t, err)
	return newTestRawEthereumTxWithKey(t, key, nonce, 10_000_000_000)
}

func newTestRawEthereumTxWithKey(t *testing.T, key *ecdsa.PrivateKey, nonce, gasFeeCap uint64) []byte {
	return newTestRawEthereumTxWithFees(t, key, nonce, gasFeeCap, 1)
}

func newTestRawEthereumTxWithFees(t *testing.T, key *ecdsa.PrivateKey, nonce, gasFeeCap, gasTipCap uint64) []byte {
	t.Helper()
	recipient := common.HexToAddress("0x0000000000000000000000000000000000000004")
	evmChainID, ok := CanopyIdsToEVMChainIdV2(1, 1)
	require.True(t, ok)
	chainID := new(big.Int).SetUint64(evmChainID)
	tx := types.MustSignNewTx(key, types.LatestSignerForChainID(chainID), &types.DynamicFeeTx{
		ChainID: chainID, Nonce: nonce, GasTipCap: new(big.Int).SetUint64(gasTipCap), GasFeeCap: new(big.Int).SetUint64(gasFeeCap),
		Gas: 21_000, To: &recipient, Value: big.NewInt(1_000_000_000_000),
	})
	bz, err := tx.MarshalBinary()
	require.NoError(t, err)
	return bz
}

func newTestRawEthereumTxLegacy(t *testing.T) []byte {
	t.Helper()
	key, err := ethCrypto.GenerateKey()
	require.NoError(t, err)
	recipient := common.HexToAddress("0x0000000000000000000000000000000000000004")
	chainID := new(big.Int).SetUint64(CanopyIdsToEVMChainId(1, 1))
	tx := types.MustSignNewTx(key, types.LatestSignerForChainID(chainID), &types.DynamicFeeTx{
		ChainID: chainID, Nonce: 2, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(10_000_000_000),
		Gas: 21_000, To: &recipient, Value: big.NewInt(1_000_000_000_000),
	})
	bz, err := tx.MarshalBinary()
	require.NoError(t, err)
	return bz
}

func TestCheckMessage(t *testing.T) {
	// predefine non message any
	nonTxAny, e := lib.NewAny(&lib.UInt64Wrapper{})
	require.NoError(t, e)
	// predefine a send message
	invalidSend := &MessageSend{
		FromAddress: newTestAddressBytes(t),
	}
	// convert the message to 'any' for transaction wrapping
	invalidMsgSendAny, e := lib.NewAny(invalidSend)
	require.NoError(t, e)
	// predefine a send message
	sendMsg := &MessageSend{
		FromAddress: newTestAddressBytes(t),
		ToAddress:   newTestAddressBytes(t),
		Amount:      100,
	}
	// convert the message to 'any' for transaction wrapping
	msgSendAny, e := lib.NewAny(sendMsg)
	require.NoError(t, e)
	tests := []struct {
		name     string
		detail   string
		msg      *anypb.Any
		expected lib.MessageI
		error    string
	}{
		{
			name:   "non message any",
			detail: "a non message any will fail",
			msg:    nonTxAny,
			error:  "invalid transaction message",
		},
		{
			name:   "check() invalid message",
			detail: "a invalid message that fails check()",
			msg:    invalidMsgSendAny,
			error:  "recipient address is empty",
		},
		{
			name:   "invalid vesting send",
			detail: "a send message with an invalid vesting schedule fails",
			msg: func() *anypb.Any {
				anyMsg, err := lib.NewAny(&MessageSend{
					FromAddress:        newTestAddressBytes(t),
					ToAddress:          newTestAddressBytes(t),
					Amount:             100,
					VestingStartHeight: 2,
					VestingCliffHeight: 3,
					VestingEndHeight:   2,
				})
				require.NoError(t, err)
				return anyMsg
			}(),
			error: "invalid vesting schedule",
		},
		{
			name:     "valid message",
			detail:   "a valid message passes",
			msg:      msgSendAny,
			expected: sendMsg,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// create a state machine instance with default parameters
			sm := newTestStateMachine(t)
			// execute the function call
			got, err := sm.CheckMessage(test.msg)
			// validate the expected error
			require.Equal(t, test.error != "", err != nil, err)
			if err != nil {
				require.ErrorContains(t, err, test.error)
				return
			}
			// validate got vs expected
			require.EqualExportedValues(t, test.expected, got)
		})
	}
}

func TestCheckFee(t *testing.T) {
	tests := []struct {
		name       string
		detail     string
		stateLimit uint64
		fee        uint64
		msg        lib.MessageI
		error      string
	}{
		{
			name:       "fee < minimum",
			detail:     "the fee is less than the parameter",
			stateLimit: 2,
			fee:        1,
			msg:        &MessageSend{},
			error:      "below state limit",
		},
		{
			name:       "fee = minimum",
			detail:     "the fee is equal to the parameter",
			stateLimit: 2,
			fee:        2,
			msg:        &MessageSend{},
		},
		{
			name:       "fee > minimum",
			detail:     "the fee is greater than the parameter",
			stateLimit: 2,
			fee:        3,
			msg:        &MessageSend{},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// create a state machine instance with default parameters
			sm := newTestStateMachine(t)
			// preset the state limit
			require.NoError(t, sm.UpdateParam("fee", ParamSendFee, &lib.UInt64Wrapper{Value: test.stateLimit}))
			// execute the function call
			err := sm.CheckFee(test.fee, test.msg)
			// validate the expected error
			require.Equal(t, test.error != "", err != nil, err)
			if err != nil {
				require.ErrorContains(t, err, test.error)
				return
			}
		})
	}
}
