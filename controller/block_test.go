package controller

import (
	"bytes"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/canopy-network/canopy/bft"
	"github.com/canopy-network/canopy/fsm"
	"github.com/canopy-network/canopy/lib"
	"github.com/canopy-network/canopy/lib/crypto"
	"github.com/canopy-network/canopy/p2p"
	"github.com/canopy-network/canopy/store"
)

// TestNextProposalTimeSkipsOldSlotsArithmetically() verifies stale proposal slots are skipped arithmetically.
func TestNextProposalTimeSkipsOldSlotsArithmetically(t *testing.T) {
	interval := 750 * time.Millisecond
	leadTime := 225 * time.Millisecond
	previous := uint64(time.Unix(1, 0).UnixMicro())
	now := time.Date(2026, time.October, 24, 12, 0, 0, 0, time.UTC)
	got := nextProposalTime(previous, now, interval, leadTime)
	minimum := now.Add(leadTime)

	require.False(t, got.Before(minimum))
	intervalMicros := uint64(interval / time.Microsecond)
	require.Zero(t, (uint64(got.UnixMicro())-(previous+intervalMicros))%intervalMicros)
}

// TestNextProposalTimeUsesImmediateNextSlotWhenReady() verifies the immediate next slot is used when sufficient lead time remains.
func TestNextProposalTimeUsesImmediateNextSlotWhenReady(t *testing.T) {
	now := time.Date(2026, time.October, 24, 12, 0, 0, 0, time.UTC)
	previous := uint64(now.UnixMicro())
	config := lib.DefaultConsensusConfig()
	interval := config.RoundRobinBlockInterval()
	require.True(t, now.Add(interval).Equal(nextProposalTime(previous, now, interval, config.BlockConsensusLeadTime())))
}

// TestValidateProposalTimeRequiresMonotonicTimestamp() verifies proposal timestamps increase monotonically.
func TestValidateProposalTimeRequiresMonotonicTimestamp(t *testing.T) {
	previous := &lib.BlockResult{BlockHeader: &lib.BlockHeader{Time: 1_000}}
	require.Error(t, validateProposalTime(999, previous))
	require.Error(t, validateProposalTime(1_000, previous))
	require.NoError(t, validateProposalTime(1_001, previous))
	require.Error(t, validateProposalTime(1_001, nil))
}

// failGetStore is a store whose Get() always fails, used to force GetAccount() and
// GetValidator() to return a nil result alongside an error, mirroring a store read failure.
type failGetStore struct {
	lib.RWStoreI
}

// Get() always returns an error so callers exercise their error handling paths.
func (failGetStore) Get([]byte) ([]byte, lib.ErrorI) {
	// return a store 'get' error to stand in for a database read failure
	return nil, lib.NewError(lib.CodeStoreGet, lib.StorageModule, "forced get failure")
}

// TestUpdateTelemetryHandlesGetAccountError ensures UpdateTelemetry() does not panic when
// GetAccount() returns a nil account together with an error (for example a store read failure).
func TestUpdateTelemetryHandlesGetAccountError(t *testing.T) {
	// build a state machine backed by a store whose Get() always fails
	sm := newFailGetStateMachine(t)
	// build a minimal controller wired to the failing state machine (nil Metrics is safe)
	c := &Controller{
		Address:   bytes.Repeat([]byte{1}, crypto.AddressSize),
		FSM:       sm,
		isSyncing: &atomic.Bool{},
		log:       lib.NewNullLogger(),
	}
	// build a minimal block and quorum certificate for the telemetry update
	block := &lib.Block{BlockHeader: &lib.BlockHeader{}}
	qc := &lib.QuorumCertificate{}
	// the telemetry update must tolerate a failing account lookup without panicking
	require.NotPanics(t, func() {
		c.UpdateTelemetry(qc, block, 0)
	})
}

// newFailGetStateMachine builds a minimal StateMachine backed by a store whose Get() always fails.
func newFailGetStateMachine(t *testing.T) *fsm.StateMachine {
	t.Helper()
	// create an empty state machine
	sm := &fsm.StateMachine{}
	// wire in the failing store through the exported setter
	sm.SetStore(failGetStore{})
	// the cache is an unexported field with no setter; allocate it via reflection so that
	// GetAccount()'s cache lookup does not nil-panic before it reaches the failing store
	field := reflect.ValueOf(sm).Elem().FieldByName("cache")
	require.True(t, field.IsValid())
	// allocate a fresh cache value
	cacheValue := reflect.New(field.Type().Elem())
	// initialize the 'accounts' map so the cache lookup is a clean miss
	accounts := cacheValue.Elem().FieldByName("accounts")
	reflect.NewAt(accounts.Type(), unsafe.Pointer(accounts.UnsafeAddr())).Elem().Set(reflect.MakeMap(accounts.Type()))
	// set the cache field on the state machine
	reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().Set(cacheValue)
	return sm
}

// Root height tests below

// testRCManager is a minimal root chain manager that reports the latest root height and committees by root height
type testRCManager struct {
	lib.RCManagerI
	height     uint64
	committees map[uint64]*lib.ConsensusValidators
}

// GetHeight() returns the configured latest root height
func (t *testRCManager) GetHeight(_ uint64) uint64 { return t.height }

// GetValidatorSet() returns the configured committee at a root height, sharing it between calls like a cache does
func (t *testRCManager) GetValidatorSet(_, _, rootHeight uint64) (lib.ValidatorSet, lib.ErrorI) {
	return lib.ValidatorSet{ValidatorSet: t.committees[rootHeight]}, nil
}

// rootHeightTestChain is a minimal committed chain used to exercise the active root height logic
type rootHeightTestChain struct {
	t  *testing.T
	db lib.StoreI
	c  *Controller
	rc *testRCManager
}

// newRootHeightTestChain() creates a chain with a committed genesis state that sets the root chain id
func newRootHeightTestChain(t *testing.T, chainId, rootChainId, latestRootHeight uint64) *rootHeightTestChain {
	t.Helper()
	log := lib.NewNullLogger()
	db, err := store.NewStoreInMemory(log)
	require.NoError(t, err)
	// write the root chain id into the genesis state so every historical version has one
	genesis := &fsm.StateMachine{}
	genesis.SetStore(db)
	consParams := fsm.DefaultParams().Consensus
	consParams.RootChainId = rootChainId
	consParams.ProtocolVersion = fsm.NewProtocolVersion(0, fsm.PinnedRootHeightProtocolVersion)
	require.NoError(t, genesis.SetParamsCons(consParams))
	_, err = db.Commit()
	require.NoError(t, err)
	// create the state machine on top of the committed genesis
	config := lib.DefaultConfig()
	config.ChainId = chainId
	sm, err := fsm.New(config, db, nil, nil, log)
	require.NoError(t, err)
	rc := &testRCManager{height: latestRootHeight}
	return &rootHeightTestChain{t: t, db: db, rc: rc, c: &Controller{FSM: sm, Config: config, RCManager: rc, log: log}}
}

// commit() commits the next block with a certificate signed at rootHeight that records rootBuildHeight
func (r *rootHeightTestChain) commit(rootHeight, rootBuildHeight uint64) {
	r.t.Helper()
	height := r.c.FSM.Height()
	require.NoError(r.t, r.db.IndexQC(&lib.QuorumCertificate{
		Header:  &lib.View{Height: height, RootHeight: rootHeight, ChainId: r.c.Config.ChainId},
		Results: &lib.CertificateResult{RootBuildHeight: rootBuildHeight},
	}))
	require.NoError(r.t, r.db.IndexBlock(&lib.BlockResult{BlockHeader: &lib.BlockHeader{Height: height}}))
	_, err := r.db.Commit()
	require.NoError(r.t, err)
	_, err = r.c.FSM.Initialize(r.db)
	require.NoError(r.t, err)
}

// setRootChainId() changes the root chain id in the state of the block being built
func (r *rootHeightTestChain) setRootChainId(rootChainId uint64) {
	r.t.Helper()
	consParams, err := r.c.FSM.GetParamsCons()
	require.NoError(r.t, err)
	consParams.RootChainId = rootChainId
	require.NoError(r.t, r.c.FSM.SetParamsCons(consParams))
}

// disableUpgrade() sets the chain to the version before root height pinning.
func (r *rootHeightTestChain) disableUpgrade() {
	r.t.Helper()
	consParams, err := r.c.FSM.GetParamsCons()
	require.NoError(r.t, err)
	consParams.ProtocolVersion = fsm.NewProtocolVersion(0, fsm.PinnedRootHeightProtocolVersion-1)
	require.NoError(r.t, r.c.FSM.SetParamsCons(consParams))
}

func TestActiveRootHeight(t *testing.T) {
	const nestedId, rootId, latest = uint64(2), uint64(1), uint64(110)
	tests := []struct {
		name           string
		detail         string
		chainId        uint64
		build          func(r *rootHeightTestChain)
		expectedHeight uint64
		expectedPinned bool
	}{
		{
			name:           "own root",
			detail:         "an own root chain always uses its latest root height",
			chainId:        rootId,
			build:          func(r *rootHeightTestChain) { r.commit(100, 103) },
			expectedHeight: latest,
		},
		{
			name:           "no committed block",
			detail:         "the first height has no record to pin to",
			chainId:        nestedId,
			build:          func(r *rootHeightTestChain) {},
			expectedHeight: latest,
		},
		{
			name:           "pre-upgrade block",
			detail:         "a last block without a root build height falls back to the latest root height",
			chainId:        nestedId,
			build:          func(r *rootHeightTestChain) { r.commit(100, 0) },
			expectedHeight: latest,
		},
		{
			name:           "pinned to the recorded root build height",
			detail:         "the recorded root build height pins the committee of the next height",
			chainId:        nestedId,
			build:          func(r *rootHeightTestChain) { r.commit(100, 103) },
			expectedHeight: 103,
			expectedPinned: true,
		},
		{
			name:           "never below the last signing committee",
			detail:         "if the last certificate was signed at a newer root height, use it",
			chainId:        nestedId,
			build:          func(r *rootHeightTestChain) { r.commit(105, 100) },
			expectedHeight: 105,
			expectedPinned: true,
		},
		{
			name:    "root chain switch",
			detail:  "a record from the previous root chain is ignored after a root chain switch",
			chainId: nestedId,
			build: func(r *rootHeightTestChain) {
				r.commit(100, 103)
				r.setRootChainId(3)
				r.commit(104, 106)
			},
			expectedHeight: latest,
		},
		{
			name:    "before the upgrade",
			detail:  "a nested chain follows the latest root height until the pinned root height is enabled",
			chainId: nestedId,
			build: func(r *rootHeightTestChain) {
				r.commit(100, 103)
				r.disableUpgrade()
			},
			expectedHeight: latest,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := newRootHeightTestChain(t, test.chainId, rootId, latest)
			test.build(r)
			height, pinned := r.c.ActiveRootHeight()
			require.Equal(t, test.expectedHeight, height, test.detail)
			require.Equal(t, test.expectedPinned, pinned, test.detail)
		})
	}
}

func TestCheckRootBuildHeight(t *testing.T) {
	tests := []struct {
		name          string
		detail        string
		chainId       uint64
		rcBuildHeight uint64
		disabled      bool
		expectErr     bool
	}{
		{name: "delayed proposal", detail: "a valid build height is still accepted after the root advances more than 20 blocks", chainId: 2, rcBuildHeight: 105},
		{name: "equal to the record", detail: "the record may stay the same", chainId: 2, rcBuildHeight: 100},
		{name: "zero", detail: "an empty root build height can't pin a committee", chainId: 2, rcBuildHeight: 0, expectErr: true},
		{name: "backwards", detail: "the record must never go backwards", chainId: 2, rcBuildHeight: 99, expectErr: true},
		{name: "ahead of replica", detail: "the replica can't load a committee it doesn't know", chainId: 2, rcBuildHeight: 151, expectErr: true},
		{name: "own root", detail: "own root chains aren't checked", chainId: 1, rcBuildHeight: 0},
		{name: "before the upgrade", detail: "nothing is checked until the pinned root height is enabled", chainId: 2, rcBuildHeight: 0, disabled: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := newRootHeightTestChain(t, test.chainId, 1, 150)
			r.commit(100, 100)
			if test.disabled {
				r.disableUpgrade()
			}
			err := r.c.CheckRootBuildHeight(test.rcBuildHeight)
			require.Equal(t, test.expectErr, err != nil, test.detail)
		})
	}
}

func TestCheckActiveRootHeight(t *testing.T) {
	tests := []struct {
		name       string
		detail     string
		record     uint64
		rootHeight uint64
		disabled   bool
		expectErr  bool
	}{
		{name: "pinned committee", detail: "signed by the pinned committee", record: 103, rootHeight: 103},
		{name: "newer committee", detail: "a newer committee than the pinned one is rejected", record: 103, rootHeight: 110, expectErr: true},
		{name: "older committee", detail: "an older committee than the pinned one is rejected", record: 103, rootHeight: 102, expectErr: true},
		{name: "not pinned", detail: "without a record nothing is enforced", record: 0, rootHeight: 1},
		{name: "before the upgrade", detail: "nothing is enforced until the pinned root height is enabled", record: 103, rootHeight: 102, disabled: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := newRootHeightTestChain(t, 2, 1, 110)
			r.commit(100, test.record)
			if test.disabled {
				r.disableUpgrade()
			}
			err := r.c.CheckActiveRootHeight(&lib.QuorumCertificate{Header: &lib.View{RootHeight: test.rootHeight}})
			require.Equal(t, test.expectErr, err != nil, test.detail)
		})
	}
}

func TestPinnedCommitteeHandoff(t *testing.T) {
	r := newRootHeightTestChain(t, 2, 1, 110)
	r.commit(100, 103)
	require.NoError(t, r.c.FSM.CheckProtocolVersion())

	current := &lib.QuorumCertificate{Header: &lib.View{RootHeight: 103}}
	next := &lib.QuorumCertificate{Header: &lib.View{RootHeight: 110}}
	require.NoError(t, r.c.CheckActiveRootHeight(current))
	require.Equal(t, lib.ErrWrongRootHeight(), r.c.CheckActiveRootHeight(next))

	r.commit(103, 110)
	height, pinned := r.c.ActiveRootHeight()
	require.True(t, pinned)
	require.Equal(t, uint64(110), height)
	require.NoError(t, r.c.CheckActiveRootHeight(next))
	require.Equal(t, lib.ErrWrongRootHeight(), r.c.CheckActiveRootHeight(current))
}

func TestUpdateRootChainInfoReset(t *testing.T) {
	validators := &lib.ConsensusValidators{ValidatorSet: []*lib.ConsensusValidator{{VotingPower: 1}}}
	tests := []struct {
		name          string
		detail        string
		chainId       uint64
		lastValidator *lib.ConsensusValidators
		disabled      bool
		expectReset   bool
		expectNewComm bool
	}{
		{name: "nested", detail: "root updates never reset a nested chain's bft", chainId: 2, lastValidator: validators},
		{name: "nested bootstrap", detail: "a newly formed committee still kicks off consensus", chainId: 2, lastValidator: nil, expectReset: true},
		{name: "own root", detail: "own root chains keep resetting on their own updates", chainId: 1, lastValidator: validators, expectReset: true, expectNewComm: true},
		{name: "nested before the upgrade", detail: "nested chains reset on root updates until the pinned root height is enabled", chainId: 2, lastValidator: validators, disabled: true, expectReset: true, expectNewComm: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := newRootHeightTestChain(t, test.chainId, 1, 110)
			if test.disabled {
				r.disableUpgrade()
			}
			r.c.Mempool = &Mempool{}
			r.c.Consensus = &bft.BFT{ResetBFT: make(chan bft.ResetBFT, 1)}
			r.c.UpdateRootChainInfo(&lib.RootChainInfo{
				RootChainId:      1,
				Height:           110,
				ValidatorSet:     &lib.ConsensusValidators{},
				LastValidatorSet: test.lastValidator,
			})
			require.Equal(t, test.expectReset, len(r.c.Consensus.ResetBFT) == 1, test.detail)
			if test.expectReset {
				require.Equal(t, test.expectNewComm, (<-r.c.Consensus.ResetBFT).IsRootChainUpdate, test.detail)
			}
		})
	}
}

func TestUpdateActiveMustConnect(t *testing.T) {
	self := []byte("self")
	// must connects are only sent when self is a member of the committee
	newCommittee := func(netAddress string) *lib.ConsensusValidators {
		return &lib.ConsensusValidators{ValidatorSet: []*lib.ConsensusValidator{
			{PublicKey: self, NetAddress: "tcp://self", VotingPower: 1},
			{PublicKey: []byte(netAddress), NetAddress: netAddress, VotingPower: 1},
		}}
	}
	tests := []struct {
		name     string
		detail   string
		build    func(r *rootHeightTestChain)
		latest   *lib.ConsensusValidators
		expected string
	}{
		{
			name:     "pinned",
			detail:   "the must connects follow the pinned committee, not the latest one",
			build:    func(r *rootHeightTestChain) { r.commit(100, 103) },
			latest:   newCommittee("tcp://latest"),
			expected: "tcp://pinned",
		},
		{
			name:     "not pinned",
			detail:   "without a record the latest committee is the active one",
			build:    func(r *rootHeightTestChain) {},
			latest:   newCommittee("tcp://latest"),
			expected: "tcp://latest",
		},
		{
			name:   "not pinned without latest",
			detail: "after a block, an unpinned committee is left to the root updates",
			build:  func(r *rootHeightTestChain) {},
		},
		{
			name:   "before the upgrade",
			detail: "after a block, nothing changes until the pinned root height is enabled",
			build: func(r *rootHeightTestChain) {
				r.commit(100, 103)
				r.disableUpgrade()
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := newRootHeightTestChain(t, 2, 1, 110)
			r.rc.committees = map[uint64]*lib.ConsensusValidators{103: newCommittee("tcp://pinned")}
			r.c.PublicKey = self
			r.c.P2P = &p2p.P2P{MustConnectsReceiver: make(chan []*lib.PeerAddress, 2)}
			test.build(r)
			// update twice, a shared committee must resolve to the same address every time
			r.c.UpdateActiveMustConnect(test.latest)
			r.c.UpdateActiveMustConnect(test.latest)
			if test.expected == "" {
				require.Empty(t, r.c.P2P.MustConnectsReceiver, test.detail)
				return
			}
			expected := test.expected
			require.NoError(t, lib.ResolveAndReplacePort(&expected, r.c.Config.ChainId))
			require.Len(t, r.c.P2P.MustConnectsReceiver, 2, test.detail)
			for range 2 {
				mustConnects := <-r.c.P2P.MustConnectsReceiver
				require.Len(t, mustConnects, 2, test.detail)
				require.Equal(t, expected, mustConnects[1].NetAddress, test.detail)
			}
		})
	}
}
