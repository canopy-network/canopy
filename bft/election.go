package bft

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/big"
	"math/bits"
	"sort"

	"github.com/canopy-network/canopy/lib"
	"github.com/canopy-network/canopy/lib/crypto"
)

// In the election phase, each validator signs the view seed to prove participation.
// Its publicly computable score is weighted by stake. A signer gets the same score
// for every valid signature on that view.

const (
	vrfFloatPrec                    = uint(8 * (crypto.HashSize + 1)) // the precision of a float is set to the number of bits just larger than the hash size
	maxCandidates                   = 10                              // maximum number of candidates despite the committee size
	minCandidates                   = 1                               // minimum number of candidates despite the committee size
	percentOfValidatorsAsCandidates = 10                              // the target percent of validators who should be candidates based on committee size
)

var maxHashAsFloat *big.Float

func init() {
	// big.Float version of MaxHash
	maxHashAsFloat = new(big.Float).SetInt(new(big.Int).SetBytes(crypto.MaxHash)).SetPrec(vrfFloatPrec)
}

// SortitionParams are the input params to run the Sortition function
type SortitionParams struct {
	*lib.SortitionData                    // the seed data used for sortition
	PrivateKey         crypto.PrivateKeyI // the private key of the Validator
}

// SortitionVerifyParams are the input params to verify the Sortition function
type SortitionVerifyParams struct {
	*lib.SortitionData                   // seed data the peer used for sortition
	Signature          []byte            // the VRF out of the peer
	PublicKey          crypto.PublicKeyI // the public key of the peer
}

// Sortition computes the election score and signs the view seed.
func Sortition(p *SortitionParams) (out []byte, vrf *lib.Signature, isCandidate bool) {
	seed := lib.FormatInputIntoSeed(p.LastProposerAddresses, p.RootHeight, p.Height, p.Round)
	vrf = signElectionSeed(seed, p.PrivateKey)
	out, isCandidate = sortition(p.VotingPower, p.TotalPower, p.TotalValidators, seed, vrf.PublicKey, vrf.Signature)
	return
}

// VerifyCandidate verifies that a remote peer is in fact a Leader Candidate by running the IsCandidate function using the provided VRF out
func VerifyCandidate(p *SortitionVerifyParams) (out []byte, isCandidate bool) {
	if p == nil {
		return nil, false
	}
	// build the seed data
	msg := lib.FormatInputIntoSeed(p.LastProposerAddresses, p.RootHeight, p.Height, p.Round)
	// validate the VRF out
	if !p.PublicKey.VerifyBytes(msg, p.Signature) {
		return nil, false
	}
	// validate the Candidacy by running the IsCandidate function using the Candidate values
	return sortition(p.VotingPower, p.TotalPower, p.TotalValidators, msg, p.PublicKey.Bytes(), p.Signature)
}

// sortition checks the public score against the stake-weighted candidate threshold.
func sortition(votingPower, totalPower, totalValidators uint64, seed, publicKey, signature []byte) (out []byte, isCandidate bool) {
	// FN-DSA proofs are randomized. Bind the public score to the view and validator.
	if len(publicKey) == crypto.BLS12381PubKeySize {
		out = crypto.Hash(signature)
	} else {
		out = crypto.Hash(append(seed, publicKey...))
	}
	isCandidate = IsCandidate(votingPower, totalPower, expectedCandidates(totalValidators), out)
	return
}

// VRFCandidate is a comparable structure that enables the selection of the Leader between candidates
type VRFCandidate struct {
	PublicKey crypto.PublicKeyI // the public key of the Candidate
	Out       []byte            // the hash of the VRF signature
}

// SelectProposerFromCandidates() chooses the `Leader` by comparing the pre-validated VRF Candidates, no candidates falls back to StakeWeightedRandom selection
func SelectProposerFromCandidates(candidates []VRFCandidate, data *lib.SortitionData, v *lib.ConsensusValidators) (proposerPubKey []byte) {
	// if there are no candidates, fallback to StakeWeightedRandom
	if len(candidates) == 0 {
		return lib.WeightedPseudorandom(&lib.PseudorandomParams{
			SortitionData: data,
			ValidatorSet:  v,
		}).Bytes()
	}
	// find the smallest VRF out among all candidates
	var smallest *big.Int
	for _, c := range candidates {
		candidate := new(big.Int).SetBytes(crypto.Hash(c.Out))
		if smallest == nil || lib.BigLess(candidate, smallest) {
			proposerPubKey = c.PublicKey.Bytes()
			smallest = candidate
		}
	}
	return
}

// SelectProposerWeightedRoundRobin() maps a deterministic chain-and-view schedule into the validator set's canonical stake intervals.
func SelectProposerWeightedRoundRobin(view *lib.View, validators *lib.ConsensusValidators, totalPower uint64) ([]byte, error) {
	if view == nil {
		return nil, fmt.Errorf("select deterministic proposer: nil view")
	}
	if validators == nil || len(validators.ValidatorSet) == 0 || totalPower == 0 {
		return nil, fmt.Errorf("select deterministic proposer: empty validator set")
	}
	// Canonicalize validators so root-chain slice ordering cannot change the schedule or stake intervals.
	canonicalSet := append([]*lib.ConsensusValidator(nil), validators.ValidatorSet...)
	sort.Slice(canonicalSet, func(i, j int) bool {
		if canonicalSet[i] == nil {
			return canonicalSet[j] != nil
		}
		if canonicalSet[j] == nil {
			return false
		}
		return bytes.Compare(canonicalSet[i].PublicKey, canonicalSet[j].PublicKey) < 0
	})
	var actualPower uint64
	for _, validator := range canonicalSet {
		if validator == nil {
			return nil, fmt.Errorf("select deterministic proposer: nil validator")
		}
		if validator.VotingPower > ^uint64(0)-actualPower {
			return nil, fmt.Errorf("select deterministic proposer: voting power overflow")
		}
		actualPower += validator.VotingPower
	}
	if actualPower != totalPower {
		return nil, fmt.Errorf("select deterministic proposer: total power mismatch: expected %d, got %d", totalPower, actualPower)
	}
	powerIndex := weightedRoundRobinPowerIndex(view, totalPower)
	var powerCount uint64
	for _, validator := range canonicalSet {
		powerCount += validator.VotingPower
		if powerCount > powerIndex {
			return validator.PublicKey, nil
		}
	}
	return nil, fmt.Errorf("select deterministic proposer: no validator for power index %d", powerIndex)
}

// weightedRoundRobinPowerIndex() maps a consensus view into the validator set's total voting-power range.
func weightedRoundRobinPowerIndex(view *lib.View, totalPower uint64) uint64 {
	// Fixed Weyl increments keep adjacent tickets over one third of the uint64 space apart while chain identity rotates the schedule.
	const (
		heightStride uint64 = 0x9e3779b97f4a7c15 // golden-ratio Weyl increment
		roundStride  uint64 = 0x6a09e667f3bcc909 // sqrt(2)-1 Weyl increment
	)
	seed := make([]byte, 0, len("canopy-weighted-round-robin")+2*8)
	seed = append(seed, []byte("canopy-weighted-round-robin")...)
	seed = binary.BigEndian.AppendUint64(seed, view.NetworkId)
	seed = binary.BigEndian.AppendUint64(seed, view.ChainId)
	scheduleHash := crypto.Hash(seed)
	offset := binary.BigEndian.Uint64(scheduleHash[:8])
	height := view.Height
	if height != 0 {
		height--
	}
	ticket := offset + height*heightStride + view.Round*roundStride
	// Scaling instead of taking ticket modulo totalPower limits a one-unit power increase to a one-index movement.
	powerIndex, _ := bits.Mul64(ticket, totalPower)
	return powerIndex
}

// VRF signs the public election seed as a proof of participation.
func VRF(lastNProposers [][]byte, rootHeight, height, round uint64, privateKey crypto.PrivateKeyI) *lib.Signature {
	// generate the seed data that all Validators use during this View
	vrfIn := lib.FormatInputIntoSeed(lastNProposers, rootHeight, height, round)
	return signElectionSeed(vrfIn, privateKey)
}

func signElectionSeed(seed []byte, privateKey crypto.PrivateKeyI) *lib.Signature {
	return &lib.Signature{
		PublicKey: privateKey.PublicKey().Bytes(),
		Signature: privateKey.Sign(seed),
	}
}

// IsCandidate: determines if the Validator is a Candidate from their voting power and VRF output
// - Creates a candidacy cutoff point for a Validator based on their stake (more stake = higher chance of being a Candidate)
// - Checks if number(vrfOut) is below the cutoff
func IsCandidate(votingPower, totalVotingPower, expectedCandidates uint64, vrfOut []byte) bool {
	// safety checks
	if totalVotingPower == 0 || expectedCandidates == 0 {
		return false
	}
	// use big.Float logic
	vPower, totalVPower, expCand := lib.Uint64ToBigFloat(votingPower), lib.Uint64ToBigFloat(totalVotingPower), lib.Uint64ToBigFloat(expectedCandidates)
	// candidateCutoff = voting power * expected candidates / totalVotingPower
	candidateCutoff, _ := new(big.Float).Quo(new(big.Float).Mul(vPower, expCand), totalVPower).Float64() // may be > 1 if expCandidates > 1
	// if VRF is under the candidateCutoff
	return toFloatBetween0And1(vrfOut) < candidateCutoff
}

// expectedCandidates() returns the number of expected candidates based on the committee size within the defined limits
func expectedCandidates(totalValidators uint64) uint64 {
	candidates := lib.Uint64Percentage(totalValidators, percentOfValidatorsAsCandidates)
	if candidates < minCandidates {
		return minCandidates
	}
	if candidates > maxCandidates {
		return maxCandidates
	}
	return candidates
}

// toFloatBetween0And1 converts a hash into a floating point number between 0 and 1
func toFloatBetween0And1(vrfOut []byte) float64 {
	if len(vrfOut) == 0 {
		return 0
	}
	f := new(big.Float).SetPrec(vrfFloatPrec)
	f.SetInt(new(big.Int).SetBytes(vrfOut[:]))
	prob, _ := new(big.Float).Quo(f, maxHashAsFloat).Float64()
	return prob
}
