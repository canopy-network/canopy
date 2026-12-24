package lib

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"testing"

	"github.com/canopy-network/canopy/lib/crypto"
	"github.com/stretchr/testify/require"
)

func TestCertificateCheckBasic(t *testing.T) {
	block := &Block{BlockHeader: &BlockHeader{Height: 1}}
	_, err := block.BlockHeader.SetHash()
	require.NoError(t, err)
	blkBytes, _ := Marshal(block)
	// predefine qc results
	results := &CertificateResult{
		RewardRecipients: &RewardRecipients{
			PaymentPercents: []*PaymentPercents{
				{
					Address: newTestAddressBytes(t),
					ChainId: CanopyChainId,
					Percent: 100,
				},
			},
		},
	}
	// define test cases
	tests := []struct {
		name   string
		detail string
		qc     *QuorumCertificate
		error  string
	}{
		{
			name:   "empty",
			detail: "the qc is nil or empty",
			qc:     nil,
			error:  "empty quorum certificate",
		},
		{
			name:   "view empty",
			detail: "the qc view is nil or empty",
			qc: &QuorumCertificate{
				ProposerKey: newTestPublicKeyBytes(t),
			},
			error: "empty view",
		},
		{
			name:   "invalid block hash",
			detail: "the block hash is an invalid length",
			qc: &QuorumCertificate{
				Header:      &View{},
				ResultsHash: crypto.Hash([]byte("hash")),
				ProposerKey: newTestPublicKeyBytes(t),
			},
			error: "invalid block hash",
		},
		{
			name:   "invalid results hash",
			detail: "the results hash is an invalid length",
			qc: &QuorumCertificate{
				Header:      &View{},
				BlockHash:   crypto.Hash([]byte("h")),
				ResultsHash: []byte("wrong_length"),
				ProposerKey: newTestPublicKeyBytes(t),
			},
			error: "invalid results hash",
		},
		{
			name:   "mismatch results hash",
			detail: "the results hash does not match the results",
			qc: &QuorumCertificate{
				Header:      &View{},
				BlockHash:   crypto.Hash([]byte("h")),
				ResultsHash: crypto.Hash([]byte("h")),
				Results:     results,
				ProposerKey: newTestPublicKeyBytes(t),
			},
			error: "mismatch results hash",
		},
		{
			name:   "mismatch block hash",
			detail: "the block hash does not match the block",
			qc: &QuorumCertificate{
				Header:      &View{},
				Block:       blkBytes,
				BlockHash:   crypto.Hash([]byte("b")),
				ResultsHash: results.Hash(),
				Results:     results,
				ProposerKey: newTestPublicKeyBytes(t),
			},
			error: "mismatch qc block hash",
		},
		{
			name:   "empty aggregate signature",
			detail: "the aggregate signature is empty",
			qc: &QuorumCertificate{
				Header:      &View{},
				Block:       blkBytes,
				BlockHash:   block.BlockHeader.Hash,
				ResultsHash: results.Hash(),
				Results:     results,
				ProposerKey: newTestPublicKeyBytes(t),
			},
			error: "empty aggregate signature",
		},
		{
			name:   "no error",
			detail: "the happy path",
			qc: &QuorumCertificate{
				Header:      &View{},
				Block:       blkBytes,
				BlockHash:   block.BlockHeader.Hash,
				ResultsHash: results.Hash(),
				Results:     results,
				ProposerKey: newTestPublicKeyBytes(t),
				Signature: &AggregateSignature{
					Signature: bytes.Repeat([]byte("F"), 96),
					Bitmap:    []byte("bm"),
				},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// execute the function call
			err := test.qc.CheckBasic()
			// validate if an error is expected
			require.Equal(t, err != nil, test.error != "", err)
			// validate actual error if any
			if err != nil {
				require.ErrorContains(t, err, test.error)
			}
		})
	}
}

func TestCertificateMarshalJSON(t *testing.T) {
	// predefine qc results
	results := &CertificateResult{
		RewardRecipients: &RewardRecipients{
			PaymentPercents: []*PaymentPercents{
				{
					Address: newTestAddressBytes(t),
					Percent: 100,
				},
			},
		},
	}
	// predefine a quorum certificate
	qc := &QuorumCertificate{
		Header: &View{
			NetworkId:  1,
			ChainId:    CanopyChainId,
			Height:     1,
			RootHeight: 1,
			Round:      1,
		},
		Results:     results,
		ResultsHash: results.Hash(),
		Block:       []byte("block"),
		BlockHash:   crypto.Hash([]byte("block")),
		ProposerKey: newTestPublicKeyBytes(t),
		Signature: &AggregateSignature{
			Signature: bytes.Repeat([]byte("F"), 96),
			Bitmap:    []byte("bit_map"),
		},
	}
	// convert to json bytes
	qcBytes, err := json.Marshal(qc)
	require.NoError(t, err)
	// define a new variable to unmarshal into
	got := new(QuorumCertificate)
	// convert bytes to object
	require.NoError(t, json.Unmarshal(qcBytes, got))
	// compare got vs expected
	require.EqualExportedValues(t, qc, got)
}

func TestCertificateSignBytes(t *testing.T) {
	// predefine qc results
	results := &CertificateResult{
		RewardRecipients: &RewardRecipients{
			PaymentPercents: []*PaymentPercents{
				{
					Address: newTestAddressBytes(t),
					ChainId: CanopyChainId,
					Percent: 100,
				},
			},
		},
	}
	// predefine a quorum certificate
	qc := &QuorumCertificate{
		Header: &View{
			NetworkId:  1,
			ChainId:    CanopyChainId,
			Height:     1,
			RootHeight: 1,
			Round:      1,
		},
		Results:     results,
		ResultsHash: results.Hash(),
		Block:       []byte("block"),
		BlockHash:   crypto.Hash([]byte("block")),
		ProposerKey: newTestPublicKeyBytes(t),
		Signature: &AggregateSignature{
			Signature: bytes.Repeat([]byte("F"), 96),
			Bitmap:    []byte("bit_map"),
		},
	}
	// temp variables to save values
	results, block, aggregateSignature := qc.Results, qc.Block, qc.Signature
	// remove the values from the struct
	qc.Results, qc.Block, qc.Signature = nil, nil, nil
	// calculate expected
	expected, _ := Marshal(qc)
	// add back the removed values
	qc.Results, qc.Block, qc.Signature = results, block, aggregateSignature
	// execute the function call
	got := qc.SignBytes()
	// check got vs expected
	require.Equal(t, expected, got)
}

func TestCheckProposalBasicNilResultsReturnsError(t *testing.T) {
	const (
		networkID = uint64(1)
		chainID   = uint64(1)
		height    = uint64(1)
	)
	block := &Block{BlockHeader: &BlockHeader{
		Height:             height,
		NetworkId:          uint32(networkID),
		Time:               1,
		LastBlockHash:      crypto.Hash([]byte("last")),
		StateRoot:          crypto.Hash([]byte("state")),
		TransactionRoot:    crypto.Hash([]byte("txroot")),
		ValidatorRoot:      crypto.Hash([]byte("vroot")),
		NextValidatorRoot:  crypto.Hash([]byte("nextvroot")),
		ProposerAddress:    newTestAddressBytes(t),
		TotalVdfIterations: 0,
	}}
	blockHash, err := block.Hash()
	require.NoError(t, err)
	blockBz, err := Marshal(block)
	require.NoError(t, err)
	qc := &QuorumCertificate{
		Header: &View{
			Height:    height,
			NetworkId: networkID,
			ChainId:   chainID,
		},
		Block:     blockBz,
		BlockHash: blockHash,
		Results:   nil,
	}
	var gotErr ErrorI
	require.NotPanics(t, func() {
		_, gotErr = qc.CheckProposalBasic(height, networkID, chainID)
	})
	require.Equal(t, ErrNilCertResults(), gotErr)
}

func TestCertificateCheckBasicAllowsNilResults(t *testing.T) {
	qc := &QuorumCertificate{
		Header:      &View{},
		BlockHash:   crypto.Hash([]byte("block")),
		ResultsHash: crypto.Hash([]byte("results")),
		Results:     nil,
		Signature: &AggregateSignature{
			Signature: bytes.Repeat([]byte("F"), 96),
			Bitmap:    []byte("bm"),
		},
	}
	require.NoError(t, qc.CheckBasic())
}

func TestEqualPayloads(t *testing.T) {
	base := &QuorumCertificate{
		Header:      &View{Height: 7},
		ProposerKey: []byte("proposer"),
		BlockHash:   crypto.Hash([]byte("block")),
		ResultsHash: crypto.Hash([]byte("results")),
		Signature:   &AggregateSignature{Signature: []byte("sig-a"), Bitmap: []byte("bm-a")},
	}
	samePayloadDifferentSig := &QuorumCertificate{
		Header:      &View{Height: 7},
		ProposerKey: []byte("proposer"),
		BlockHash:   crypto.Hash([]byte("block")),
		ResultsHash: crypto.Hash([]byte("results")),
		Signature:   &AggregateSignature{Signature: []byte("sig-b"), Bitmap: []byte("bm-b")},
	}
	tests := []struct {
		name    string
		qc      *QuorumCertificate
		compare *QuorumCertificate
		equal   bool
	}{
		{
			name:    "matching payloads ignore signatures",
			qc:      base,
			compare: samePayloadDifferentSig,
			equal:   true,
		},
		{
			name:    "nil compare",
			qc:      base,
			compare: nil,
			equal:   false,
		},
		{
			name:    "nil compare header",
			qc:      base,
			compare: &QuorumCertificate{Header: nil, ProposerKey: base.ProposerKey, BlockHash: base.BlockHash, ResultsHash: base.ResultsHash},
			equal:   false,
		},
		{
			name:    "nil receiver",
			qc:      nil,
			compare: base,
			equal:   false,
		},
		{
			name:    "nil receiver header",
			qc:      &QuorumCertificate{Header: nil},
			compare: base,
			equal:   false,
		},
		{
			name: "different height",
			qc:   base,
			compare: &QuorumCertificate{
				Header:      &View{Height: 8},
				ProposerKey: base.ProposerKey,
				BlockHash:   base.BlockHash,
				ResultsHash: base.ResultsHash,
			},
			equal: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.equal, tt.qc.EqualPayloads(tt.compare))
		})
	}
}

func TestCertificateResultsCheckBasic(t *testing.T) {
	tests := []struct {
		name   string
		detail string
		result *CertificateResult
		error  string
	}{
		{
			name:   "nil",
			detail: "certificate result is nil or empty",
			result: nil,
			error:  "certificate results is empty",
		},
		{
			name:   "nil reward recipient",
			detail: "reward recipients is nil or empty",
			result: &CertificateResult{
				RewardRecipients: nil,
			},
			error: "reward recipients is nil",
		},
		{
			name:   "payment recipients count",
			detail: "there's an invalid number of payment recipients",
			result: &CertificateResult{
				RewardRecipients: &RewardRecipients{
					PaymentPercents: nil,
				},
			},
			error: "invalid payment recipients count",
		},
		{
			name:   "empty chain id",
			detail: "the chain id cannot be empty",
			result: &CertificateResult{
				RewardRecipients: &RewardRecipients{
					PaymentPercents: []*PaymentPercents{{
						Address: newTestAddressBytes(t),
						Percent: 100,
					}},
				},
				SlashRecipients: &SlashRecipients{
					DoubleSigners: []*DoubleSigner{nil},
				},
			},
			error: "empty chain id",
		},
		{
			name:   "invalid double signer",
			detail: "a double signer can't be nil",
			result: &CertificateResult{
				RewardRecipients: &RewardRecipients{
					PaymentPercents: []*PaymentPercents{{
						Address: newTestAddressBytes(t),
						ChainId: CanopyChainId,
						Percent: 100,
					}},
				},
				SlashRecipients: &SlashRecipients{
					DoubleSigners: []*DoubleSigner{nil},
				},
			},
			error: "double signer is invalid",
		},
		{
			name:   "nil lock order",
			detail: "a lock order cannot be nil",
			result: &CertificateResult{
				RewardRecipients: &RewardRecipients{
					PaymentPercents: []*PaymentPercents{{
						Address: newTestAddressBytes(t),
						ChainId: CanopyChainId,
						Percent: 100,
					}},
				},
				Orders: &Orders{
					LockOrders: []*LockOrder{
						nil,
					},
				},
			},
			error: "lock order is nil",
		},
		{
			name:   "invalid lock order",
			detail: "a lock order send address is invalid",
			result: &CertificateResult{
				RewardRecipients: &RewardRecipients{
					PaymentPercents: []*PaymentPercents{{
						Address: newTestAddressBytes(t),
						ChainId: CanopyChainId,
						Percent: 100,
					}},
				},
				Orders: &Orders{
					LockOrders: []*LockOrder{
						{
							OrderId:             newTestOrderId(t, 0),
							BuyerSendAddress:    nil,
							BuyerReceiveAddress: nil,
							BuyerChainDeadline:  0,
						},
					},
				},
			},
			error: "invalid buyer send address",
		},
		{
			name:   "invalid lock order",
			detail: "a lock order receive address is invalid",
			result: &CertificateResult{
				RewardRecipients: &RewardRecipients{
					PaymentPercents: []*PaymentPercents{{
						Address: newTestAddressBytes(t),
						ChainId: CanopyChainId,
						Percent: 100,
					}},
				},
				Orders: &Orders{
					LockOrders: []*LockOrder{
						{
							OrderId:             newTestOrderId(t, 0),
							BuyerSendAddress:    newTestAddressBytes(t),
							BuyerReceiveAddress: nil,
							BuyerChainDeadline:  0,
						},
					},
				},
			},
			error: "invalid buyer receive address",
		},
		{
			name:   "invalid lock order",
			detail: "a lock order deadline cannot be zero",
			result: &CertificateResult{
				RewardRecipients: &RewardRecipients{
					PaymentPercents: []*PaymentPercents{{
						Address: newTestAddressBytes(t),
						ChainId: CanopyChainId,
						Percent: 100,
					}},
				},
				Orders: &Orders{
					LockOrders: []*LockOrder{
						{
							OrderId:             newTestOrderId(t, 0),
							BuyerSendAddress:    newTestAddressBytes(t),
							BuyerReceiveAddress: newTestAddressBytes(t),
							BuyerChainDeadline:  0,
						},
					},
				},
			},
			error: "lock order deadline height is invalid",
		},
		{
			name:   "invalid checkpoint hash",
			detail: "a checkpoint hash is invalid",
			result: &CertificateResult{
				RewardRecipients: &RewardRecipients{
					PaymentPercents: []*PaymentPercents{{
						Address: newTestAddressBytes(t),
						ChainId: CanopyChainId,
						Percent: 100,
					}},
				},
				Checkpoint: &Checkpoint{
					Height:    0,
					BlockHash: bytes.Repeat([]byte("F"), 101),
				},
			},
			error: "invalid block hash",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// execute function call
			err := test.result.CheckBasic()
			// validate if an error is expected
			require.Equal(t, err != nil, test.error != "", err)
			// validate actual error if any
			if err != nil {
				require.ErrorContains(t, err, test.error)
			}
		})
	}
}

func TestCheckpointHash(t *testing.T) {
	// pre-define a certificate result object
	result := &CertificateResult{
		RewardRecipients: &RewardRecipients{
			PaymentPercents: []*PaymentPercents{{
				Address: newTestAddressBytes(t),
				Percent: 100,
			}},
		},
		Orders: &Orders{
			LockOrders: []*LockOrder{
				{
					OrderId:             newTestOrderId(t, 0),
					BuyerReceiveAddress: newTestAddressBytes(t),
					BuyerChainDeadline:  0,
				},
			},
			ResetOrders: [][]byte{newTestOrderId(t, 0)},
			CloseOrders: [][]byte{newTestOrderId(t, 1)},
		},
		Checkpoint: &Checkpoint{
			Height:    1,
			BlockHash: []byte("hash"),
		},
	}
	// calculate expected
	bz, err := Marshal(result)
	require.NoError(t, err)
	expected := crypto.Hash(bz)
	// execute function call
	got := result.Hash()
	// compare got vs expected
	require.Equal(t, expected, got)
}

func TestCheckpointJSONHexEncoding(t *testing.T) {
	original := &Checkpoint{
		Height:    5,
		BlockHash: []byte{0x0a, 0xbb},
	}
	bz, err := json.Marshal(original)
	require.NoError(t, err)
	require.Contains(t, string(bz), `"0abb"`, "block hash should be hex encoded")

	var decoded Checkpoint
	require.NoError(t, json.Unmarshal(bz, &decoded))
	require.Equal(t, original.Height, decoded.Height)
	require.Equal(t, original.BlockHash, decoded.BlockHash)
}

func TestOrdersJSONHexEncoding(t *testing.T) {
	original := &Orders{
		ResetOrders: [][]byte{{0x00, 0x11, 0xaa, 0xff}},
		CloseOrders: [][]byte{{0xde, 0xad, 0xbe, 0xef}},
	}
	encoded, err := json.Marshal(original)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"lockOrders": null,
		"resetOrders": ["0011aaff"],
		"closeOrders": ["deadbeef"]
	}`, string(encoded))

	decoded := new(Orders)
	require.NoError(t, json.Unmarshal(encoded, decoded))
	require.True(t, original.Equals(decoded))

	require.Error(t, json.Unmarshal([]byte(`{"resetOrders":["ABGq/w=="]}`), new(Orders)))
}

func TestRewardRecipientsCheckBasicRejectsOverflowBypass(t *testing.T) {
	recipients := &RewardRecipients{
		PaymentPercents: []*PaymentPercents{
			{
				Address: newTestAddressBytes(t, 0),
				ChainId: CanopyChainId,
				Percent: 50,
			},
			{
				Address: newTestAddressBytes(t, 1),
				ChainId: CanopyChainId,
				Percent: math.MaxUint64 - 25,
			},
		},
	}
	err := recipients.CheckBasic()
	require.Error(t, err)
	require.ErrorContains(t, err, "invalid percent allocation")
}

func TestCommitteeDataCombineRejectsPercentOverflow(t *testing.T) {
	addr := newTestAddressBytes(t, 0)
	base := &CommitteeData{
		PaymentPercents: []*PaymentPercents{
			{Address: addr, ChainId: CanopyChainId, Percent: math.MaxUint64},
		},
		NumberOfSamples: 1,
		ChainId:         CanopyChainId,
	}
	incoming := &CommitteeData{
		PaymentPercents: []*PaymentPercents{
			{Address: addr, ChainId: CanopyChainId, Percent: 1},
		},
		NumberOfSamples: 1,
		ChainId:         CanopyChainId,
	}
	err := base.Combine(incoming, CanopyChainId)
	require.Error(t, err)
	require.ErrorContains(t, err, "invalid percent allocation")
}

func TestOrdersCheckBasicRejectsOversizedLists(t *testing.T) {
	tests := []struct {
		name   string
		orders *Orders
	}{
		{
			name: "lock orders",
			orders: &Orders{
				LockOrders: make([]*LockOrder, MaxOrdersPerDexBatch+1),
			},
		},
		{
			name: "reset orders",
			orders: &Orders{
				ResetOrders: make([][]byte, MaxOrdersPerDexBatch+1),
			},
		},
		{
			name: "close orders",
			orders: &Orders{
				CloseOrders: make([][]byte, MaxOrdersPerDexBatch+1),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.orders.CheckBasic()
			require.Error(t, err)
			require.ErrorContains(t, err, "too many dex orders")
		})
	}
}

func newTestOrderId(_ *testing.T, variant int) []byte {
	return []byte(fmt.Sprintf("%d", variant))
}

func TestCertificateResultEqualsRootBuildHeight(t *testing.T) {
	a := &CertificateResult{RootBuildHeight: 100}
	b := &CertificateResult{RootBuildHeight: 100}
	require.True(t, a.Equals(b), "equal root build heights must be equal")
	b.RootBuildHeight = 101
	require.False(t, a.Equals(b), "a different root build height must not be equal")
}
