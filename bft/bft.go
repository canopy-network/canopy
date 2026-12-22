package bft

import (
	"bytes"
	"cmp"
	"fmt"
	"math"
	"slices"
	"sort"
	"sync/atomic"
	"time"

	"github.com/canopy-network/canopy/lib"
	"github.com/canopy-network/canopy/lib/crypto"
)

// BFT is a structure that holds data for a Hotstuff BFT instance
type BFT struct {
	*lib.View                            // the current period during which the BFT is occurring (Height/Round/Phase)
	Votes         VotesForHeight         // 'votes' received from Replica (non-leader) Validators
	Proposals     ProposalsForHeight     // 'proposals' received from the Leader Validator(s)
	ProposerKey   []byte                 // the public key of the proposer
	ValidatorSet  ValSet                 // the current set of Validators
	CommitteeData *lib.CommitteeData     // the data for the committee for this height
	HighQC        *QC                    // the highest PRECOMMIT quorum certificate the node is aware of for this Height
	RCBuildHeight uint64                 // the build height of the locked proposal
	Block         []byte                 // the current Block being voted on (the foundational unit of the blockchain)
	BlockHash     []byte                 // the current hash of the block being voted on
	Results       *lib.CertificateResult // the current Result being voted on (reward and slash recipients)
	BlockResult   *lib.BlockResult       // the cached result of the block - allowing a validator to validate the block only once and directly commit
	SortitionData *lib.SortitionData     // the current data being used for VRF+CDF Leader Election
	VDFService    *lib.VDFService        // the verifiable delay service, run once per block as a deterrent against long-range-attacks
	HighVDF       *crypto.VDF            // the highest VDF among replicas - if the chain is using VDF for long-range-attack protection
	VDFCache      []*Message             // the cache of VDFs used for long-range-attack protection, validated at the PROPOSE phase

	ByzantineEvidence *ByzantineEvidence // evidence of faulty or malicious Validators collected during the BFT process
	PartialQCs        PartialQCs         // potentially implicating evidence that may turn into ByzantineEvidence if paired with an equivocating QC
	PacemakerMessages PacemakerMessages  // View messages from the current ValidatorSet allowing the node to synchronize to the highest +2/3 seen Round

	Controller               // reference to the Controller for callbacks like producing and validating the proposal via the plugin or gossiping commit message
	ResetBFT   chan ResetBFT // trigger that resets the BFT due to a new Target block or a new Canopy block

	advanceBFT   chan struct{} // edge-triggered notification that the current phase has enough data to advance
	futureMsgs   []*Message    // messages that arrived before the preceding block reset
	futureHeight uint64
	futureBytes  int

	syncing    *atomic.Bool  // if chain for this committee is currently catching up to latest height
	phase      atomic.Int32  // atomic mirror of View.Phase for external readers
	round      atomic.Uint64 // atomic mirror of View.Round for external readers
	deadlineMs atomic.Int64  // atomic proposal vote mode deadline in unix milliseconds for external readers

	forcedRound        uint64    // admin-scheduled round; 0 means none
	forcedRoundAt      time.Time // earliest time at which forcedRound may be entered
	forcedTimeoutRound *uint64   // pending/active timeout round override
	forceRoundTimer    *time.Timer
	roundZeroNewView   bool // a lock-preserving committee reset must exchange locks before proposing

	PhaseTimer *time.Timer // ensures the node waits for a configured duration (Round x phaseTimeout) to allow for full voter participation

	roundDeadline time.Time // coordinated absolute deadline for the current round
	// A manual round jump starts a coordinated timeout schedule at the requested time, with these fields mapping its actual round to the requested backoff level.
	roundScheduleStart   uint64
	timeoutScheduleStart uint64

	PublicKey    []byte             // self consensus public key
	PrivateKey   crypto.PrivateKeyI // self consensus private key
	Config       lib.Config         // self configuration
	Metrics      *lib.Metrics       // telemetry
	BFTStartTime time.Time          // anchor of the active coordinated round schedule
	log          lib.LoggerI        // logging
}

// ProposalVoteApproveListRoundLimit is the first round that disables approve-list proposal voting.
const ProposalVoteApproveListRoundLimit uint64 = 3

// New() creates a new instance of HotstuffBFT for a specific Committee
func New(c lib.Config, valKey crypto.PrivateKeyI, rootHeight, height uint64, con Controller, vdfEnabled bool, m *lib.Metrics, l lib.LoggerI) (*BFT, lib.ErrorI) {
	// determine if using a Verifiable Delay Function for long-range-attack protection
	var vdf *lib.VDFService
	c.RunVDF = c.RunVDF && vdfEnabled
	if c.RunVDF && c.ConsensusConfig.UsesDeterministicProposers() {
		l.Info("Fast BFT skips the VDF election exchange; disabling VDF")
		c.RunVDF = false
	}
	// calculate the targetTime from commitProcess and set the VDF
	if c.RunVDF {
		vdfTargetTime := time.Duration(float64(c.BlockTimeMS())*BlockTimeToVDFTargetCoefficient) * time.Millisecond
		vdf = lib.NewVDFService(vdfTargetTime, l)
	}
	b := &BFT{
		View: &lib.View{
			Height:     height,
			RootHeight: rootHeight,
			NetworkId:  c.NetworkID,
			ChainId:    c.ChainId,
		},
		Votes:     make(VotesForHeight),
		Proposals: make(ProposalsForHeight),
		ByzantineEvidence: &ByzantineEvidence{
			DSE: DoubleSignEvidences{},
		},
		PartialQCs:        make(PartialQCs),
		PacemakerMessages: make(PacemakerMessages),
		PublicKey:         valKey.PublicKey().Bytes(),
		PrivateKey:        valKey,
		Config:            c,
		log:               l,
		Controller:        con,
		ResetBFT:          make(chan ResetBFT, 100),
		advanceBFT:        make(chan struct{}, 1),
		syncing:           con.Syncing(),
		PhaseTimer:        lib.NewTimer(),
		forceRoundTimer:   lib.NewTimer(),
		VDFService:        vdf,
		Metrics:           m,
		HighVDF:           new(crypto.VDF),
		VDFCache:          []*Message{},
	}
	b.round.Store(b.Round)
	return b, nil
}

// CurrentPhase() returns the current consensus phase using an atomic mirror for external readers
func (b *BFT) CurrentPhase() Phase {
	if b == nil {
		return lib.Phase_ELECTION
	}
	return Phase(b.phase.Load())
}

// CurrentRound() returns the current consensus round using an atomic mirror for external readers
func (b *BFT) CurrentRound() uint64 {
	return b.round.Load()
}

// ProposalVoteDeadlineUnixMilli() returns the unix millisecond deadline for approve-list proposal voting
func (b *BFT) ProposalVoteDeadlineUnixMilli() int64 {
	return b.deadlineMs.Load()
}

// usesDeterministicProposers() reports whether the configured proposer mode is deterministic.
func (b *BFT) usesDeterministicProposers() bool {
	return b != nil && b.Config.ConsensusConfig.UsesDeterministicProposers()
}

func (b *BFT) selectDeterministicProposer() bool {
	proposer, err := SelectProposerWeightedRoundRobin(b.View, b.ValidatorSet.ValidatorSet, b.ValidatorSet.TotalPower)
	if err != nil {
		b.ProposerKey = nil
		b.log.Errorf("Unable to select deterministic proposer: %s", err.Error())
		return false
	}
	b.ProposerKey = proposer
	return true
}

// Start() initiates the HotStuff BFT service.
// - Phase Timeout ensures the node waits for a configured duration (Round x phaseTimeout) to allow for full voter participation
// This design balances synchronization speed during adverse conditions with maximizing voter participation under normal conditions
// - ResetBFT occurs upon receipt of a Quorum Certificate
//   - (a) Canopy chainId <committeeSet changed, reset but keep locks to prevent conflicting validator sets between peers during a view change>
//   - (b) Target chainId <mission accomplished, move to next height>
func (b *BFT) Start() {
	// Publish the initial root height, validator set, and committee metadata as one snapshot, just as on later height/round refreshes.
	b.RefreshRootChainInfo()
	for {
		select {
		case <-b.forceRoundTimer.C:
			func() {
				b.Controller.Lock()
				defer b.Controller.Unlock()
				b.applyForcedRound()
			}()

		// Consensus messages drive optimistic phase advancement; timers detect missing proposals, votes, and asynchronous peers.
		case <-b.advanceBFT:
			func() {
				b.Controller.Lock()
				defer b.Controller.Unlock()
				b.advanceReadyPhases()
			}()

		// EXECUTE PHASE
		// - This triggers when the phase's sleep time has expired, indicating that all expected messages for this phase should have already been received
		case <-b.PhaseTimer.C:
			func() {
				startTime := time.Now()
				b.Controller.Lock()
				defer b.Controller.Unlock()
				// Update BFT metrics
				defer b.Metrics.UpdateBFTMetrics(b.Height, b.RootHeight, b.LoadRootChainId(b.Height), b.Round, b.Phase, startTime)
				// if using VRF mode -> handle each phase
				if !b.usesDeterministicProposers() {
					b.HandlePhase()
					return
				}
				// Hold a ready commit until its agreed timestamp; every other timer expiry is the single deadline for the entire round.
				if b.Phase == CommitProcess && b.GetProposal() != nil {
					b.HandlePhase()
					return
				}
				b.RoundInterrupt()
			}()

		// RESET BFT
		// - This triggers when receiving a new Commit Block (QC) from either root-chainId (a) or the Target-ChainId (b)
		case resetBFT := <-b.ResetBFT:
			var deferred []*Message
			func() {
				b.Controller.Lock()
				defer b.Controller.Unlock()
				if resetBFT.IsRootChainUpdate {
					b.log.Info("Reset BFT (NEW_COMMITTEE)")
				} else {
					b.log.Info("Reset BFT (NEW_HEIGHT)")
				}
				b.NewHeight(resetBFT.IsRootChainUpdate)
				if b.usesDeterministicProposers() {
					b.SetHeightAnchor(resetBFT.StartTime)
					b.StartRound()
					if !resetBFT.IsRootChainUpdate {
						b.deadlineMs.Store(b.RoundDeadline(ProposalVoteApproveListRoundLimit - 1).UnixMilli())
					}
				} else {
					processTime := validProcessTime(resetBFT.StartTime, time.Duration(b.Config.BlockTimeMS())*time.Millisecond)
					b.SetWaitTimers(time.Duration(b.Config.NewHeightTimeoutMs)*time.Millisecond, processTime)
					if !resetBFT.IsRootChainUpdate {
						b.BFTStartTime = time.Now()
						b.deadlineMs.Store(b.BFTStartTime.Add(time.Duration(b.Config.BlockTimeMS()*3) * time.Millisecond).UnixMilli())
					}
				}
				// publish the new view here as the phase timer may never expire on a node outside the committee
				b.Metrics.UpdateBFTView(b.Height, b.RootHeight, b.LoadRootChainId(b.Height), b.Round, b.Phase)
				deferred = b.takeFutureMessages(b.Height)
			}()
			// Replay a next-height consensus message that overtook its finalized block only after the atomic height/committee reset is visible.
			for _, msg := range deferred {
				if err := b.HandleMessage(msg); err != nil {
					b.log.Errorf("Handling deferred consensus message failed with err: %s", err.Error())
					continue
				}
				if b.usesDeterministicProposers() {
					b.Controller.Lock()
					b.advanceReadyPhases()
					b.Controller.Unlock()
				}
			}
		}
	}
}

func validProcessTime(start time.Time, maxAge time.Duration) time.Duration {
	if since := time.Since(start); since > 0 && since < maxAge {
		return since
	}
	return 0
}

// advanceReadyPhases() executes every phase made ready by in-memory messages while the caller holds the controller lock.
func (b *BFT) advanceReadyPhases() {
	if round, ok := b.TimeoutQuorumRound(); ok {
		b.GossipTimeoutQuorum(round)
		if round >= b.Round {
			b.EnterRound(round + 1)
		}
	}
	if round, ok := b.TimeoutCatchUpRound(); ok && round > b.Round {
		b.log.Infof("Timeout evidence advanced local round to %d", round)
		b.EnterRound(round)
	}
	for b.PhaseHas23Maj() {
		phase := b.Phase
		b.HandlePhase()
		// CommitProcess waits for the block listener to persist and reset the height; this also guards against accidental phase-handler loops.
		if b.Phase == phase {
			return
		}
	}
}

// SignalPhaseAdvance() wakes the consensus loop to recheck phase readiness; duplicate signals are coalesced.
func (b *BFT) SignalPhaseAdvance() {
	if !b.usesDeterministicProposers() {
		return
	}
	select {
	case b.advanceBFT <- struct{}{}:
	default:
	}
}

// HandlePhase() is the main BFT Phase stepping loop
func (b *BFT) HandlePhase() {
	stopTimers := func() { b.PhaseTimer.Stop() }
	// if currently catching up to latest height, pause the BFT loop
	if isSyncing := b.syncing.Load(); isSyncing {
		b.log.Info("Paused BFT loop as currently syncing")
		stopTimers()
		return
	}
	// if not a validator, wait until the next block to check if became a validator
	if !b.SelfIsValidator() {
		b.log.Infof("Not in the committee for active root height %d, waiting for a new block", b.RootHeight)
		stopTimers()
		return
	}
	startTime := time.Now()
	switch b.Phase {
	case Election:
		b.StartElectionPhase()
	case ElectionVote:
		b.StartElectionVotePhase()
	case Propose:
		b.StartProposePhase()
	case ProposeVote:
		b.StartProposeVotePhase()
	case Precommit:
		b.StartPrecommitPhase()
	case PrecommitVote:
		b.StartPrecommitVotePhase()
	case Commit:
		b.StartCommitPhase()
	case CommitProcess:
		b.StartCommitProcessPhase()
	case Pacemaker:
		if !b.Pacemaker() {
			return
		}
	}
	// after each phase, set the timers for the next phase
	b.SetTimerForNextPhase(time.Since(startTime))
}

// StartElectionPhase deterministically selects the leader from the validator set and current view without sending a network message.
func (b *BFT) StartElectionPhase() {
	b.log.Info(b.View.ToString())
	if !b.usesDeterministicProposers() {
		selfValidator, err := b.ValidatorSet.GetValidator(b.PublicKey)
		if err != nil {
			b.log.Error(err.Error())
			return
		}
		lastProposers, err := b.LoadLastProposers(b.RootHeight)
		if err != nil {
			b.log.Error(err.Error())
			return
		}
		b.SortitionData = &lib.SortitionData{
			LastProposerAddresses: lastProposers.Addresses,
			RootHeight:            b.RootHeight, Height: b.Height, Round: b.Round,
			TotalValidators: b.ValidatorSet.NumValidators,
			TotalPower:      b.ValidatorSet.TotalPower, VotingPower: selfValidator.VotingPower,
		}
		_, vrf, isCandidate := Sortition(&SortitionParams{SortitionData: b.SortitionData, PrivateKey: b.PrivateKey})
		if isCandidate {
			b.log.Info("Self is a leader candidate 🗳️")
			b.SendToReplicas(b.ValidatorSet, &Message{Header: b.View.Copy(), Vrf: vrf})
		}
		return
	}
	if !b.selectDeterministicProposer() {
		return
	}
	b.log.Infof("Selected deterministic proposer %s", lib.BytesToTruncatedString(b.ProposerKey))
	// ElectionVote now acts only as a new-view vote carrying locks and evidence, so it needs no candidate collection window.
	b.SignalPhaseAdvance()
}

// StartElectionVotePhase() begins the ElectionVotePhase after the ELECTION phase timeout
// ELECTION-VOTE PHASE:
// - Replicas use the leader already derived from the validator set and view
// - Replicas send a signed (aggregable) ELECTION vote to the Leader (Proposer)
// - With this vote, the Replica attaches any Byzantine evidence or 'Locked' QC they have collected as well as their VDF output
func (b *BFT) StartElectionVotePhase() {
	b.log.Info(b.View.ToString())
	if !b.usesDeterministicProposers() {
		b.ProposerKey = SelectProposerFromCandidates(b.GetElectionCandidates(), b.SortitionData, b.ValidatorSet.ValidatorSet)
	} else if len(b.ProposerKey) == 0 {
		if !b.selectDeterministicProposer() {
			return
		}
	}
	defer func() { b.ProposerKey = nil }()
	if b.SelfIsProposer() {
		b.log.Info("Voting SELF as the proposer")
	} else {
		b.log.Infof("Voting %s as the proposer", lib.BytesToTruncatedString(b.ProposerKey))
	}
	// get locally produced Verifiable delay function
	b.HighVDF = b.VDFService.Finish()
	// sign and send vote to Proposer
	b.SendToProposer(&Message{
		Qc: &QC{ // NOTE: Replicas use the QC to communicate important information so that it's aggregable by the Leader
			Header:      b.View.Copy(),
			ProposerKey: b.ProposerKey, // using voting power, authorizes Candidate to act as the 'Leader'
		},
		HighQc:                 b.HighQC,                         // forward highest known 'Lock' for this Height, so the new Proposer may satisfy SAFE-NODE-PREDICATE
		LastDoubleSignEvidence: b.ByzantineEvidence.DSE.Evidence, // forward any evidence of DoubleSigning
		Vdf:                    b.HighVDF,                        // forward local VDF to the candidate
		RcBuildHeight:          b.RCBuildHeight,                  // forward the highQC build height (if applicable)
	})
}

// StartProposePhase() begins the ProposePhase after the ELECTION-VOTE phase timeout
// PROPOSE PHASE:
// - Leader reviews the collected vote messages from Replicas
//   - Determines the highest 'lock' (HighQC) if one exists for this Height
//   - Combines any ByzantineEvidence sent from Replicas into their own
//   - Aggregates the signatures from the Replicas to form a +2/3 threshold multi-signature
//
// - If a HighQC exists, use that as the Proposal - if not, the Leader produces a Proposal with ByzantineEvidence using the specific plugin
// - Leader creates a PROPOSE message from the Proposal and justifies the message with the +2/3 threshold multi-signature
func (b *BFT) StartProposePhase() {
	b.log.Info(b.View.ToString())
	if b.usesDeterministicProposers() {
		if len(b.ProposerKey) == 0 && !b.selectDeterministicProposer() {
			return
		}
		if !b.SelfIsProposer() {
			return
		}
	}
	vote, as, err := b.GetMajorityVote()
	if err != nil && b.usesDeterministicProposers() && b.Round == 0 && !b.roundZeroNewView {
		// Accept an already collected new-view quorum for compatibility with in-flight messages, but never wait for it on the active round-zero path.
		vote, as, err = b.roundZeroProposerProof()
	}
	if err != nil {
		return
	}
	b.log.Info("Self is the proposer")
	// select the highest VDF from the cache
	highVDF, err := b.selectHighestVDF()
	if err != nil {
		return
	}
	b.HighVDF = highVDF
	// produce new proposal or use highQC as the proposal
	if b.HighQC == nil {
		b.RCBuildHeight, b.Block, b.Results, err = b.ProduceProposal(b.ByzantineEvidence, b.HighVDF)
		if err != nil {
			b.log.Error(err.Error())
			return
		}
	} else {
		b.Block, b.Results = b.HighQC.Block, b.HighQC.Results
	}
	// Adopt a later target slot before broadcasting so an expired round timer cannot race the proposer's self-delivered proposal.
	if b.usesDeterministicProposers() {
		b.extendRoundDeadlineFromProposal(b.Block)
	}
	// send PROPOSE message to the replicas
	b.SendToReplicas(b.ValidatorSet, &Message{
		Header: b.View.Copy(),
		Qc: &QC{
			Header:      vote.Qc.Header, // the current view
			Results:     b.Results,      // the proposed `certificate results`
			ResultsHash: b.Results.Hash(),
			Block:       b.Block,
			BlockHash:   b.GetBlockHash(),
			ProposerKey: vote.Qc.ProposerKey, // self-public-key, Replicas use this to validate the Aggregate (multi) Signature
			Signature:   as,                  // justifies them as the leader
		},
		HighQc:                 b.HighQC,                         // nil or justifies the proposal
		LastDoubleSignEvidence: b.ByzantineEvidence.DSE.Evidence, // evidence is attached (if any) to validate the Proposal
		RcBuildHeight:          b.RCBuildHeight,                  // the root chain height when the block was built
	})
}

// roundZeroProposerProof() creates a one-signer proof for a fresh height; committee resets and higher rounds still require a +2/3 new-view certificate.
func (b *BFT) roundZeroProposerProof() (*Message, *lib.AggregateSignature, lib.ErrorI) {
	header := b.View.Copy()
	header.Phase = ElectionVote // retained wire value; semantically proposer proof/new-view
	vote := &Message{Qc: &QC{Header: header, ProposerKey: b.PublicKey}}
	if err := vote.Sign(b.PrivateKey); err != nil {
		return nil, nil, err
	}
	_, idx, errI := b.ValidatorSet.GetValidatorAndIdx(b.PublicKey)
	if errI != nil {
		return nil, nil, errI
	}
	multiKey := b.ValidatorSet.MultiKey.Copy()
	if err := multiKey.AddSigner(vote.Signature.Signature, idx); err != nil {
		return nil, nil, ErrUnableToAddSigner(err)
	}
	signature, err := multiKey.AggregateSignatures()
	if err != nil {
		return nil, nil, ErrAggregateSignature(err)
	}
	return vote, &lib.AggregateSignature{Signature: signature, Bitmap: multiKey.Bitmap()}, nil
}

// StartProposeVotePhase() begins the ProposeVote after the PROPOSE phase timeout
// PROPOSE-VOTE PHASE:
// - Replica reviews the message from the Leader by validating the justification (+2/3 multi-sig) proving that they are in-fact the leader
// - If the Replica is currently Locked on a previous Proposal for this Height, the new Proposal must pass the SAFE-NODE-PREDICATE
// - Replica Validates the proposal using the byzantine evidence and the specific plugin
// - Replicas send a signed (aggregable) PROPOSE vote to the Leader
func (b *BFT) StartProposeVotePhase() {
	var err lib.ErrorI
	b.log.Info(b.View.ToString())
	msg := b.GetProposal()
	if msg == nil {
		b.log.Warn("no valid message received from Proposer")
		b.RoundInterrupt()
		return
	}
	b.ProposerKey = msg.Signature.PublicKey
	if b.SelfIsProposer() {
		b.log.Infof("Proposer is SELF 👑")
	} else {
		b.log.Infof("Proposer is %s 👑", lib.BytesToTruncatedString(b.ProposerKey))
	}
	// if locked, confirm safe to unlock
	if b.HighQC != nil {
		if err := b.SafeNode(msg); err != nil {
			b.log.Error(err.Error())
			b.RoundInterrupt()
			return
		}
	}
	// ensure the build height isn't too old
	if msg.RcBuildHeight < b.CommitteeData.LastRootHeightUpdated {
		b.log.Error(lib.ErrInvalidRCBuildHeight().Error())
		b.RoundInterrupt()
		return
	}
	// ensure the build height is valid to pin the committee of the next height
	if err = b.CheckRootBuildHeight(msg.RcBuildHeight); err != nil {
		b.log.Errorf("Root build height %d rejected: %s", msg.RcBuildHeight, err.Error())
		b.RoundInterrupt()
		return
	}
	// aggregate any evidence submitted from the replicas
	byzantineEvidence := &ByzantineEvidence{
		DSE: NewDSE(msg.LastDoubleSignEvidence),
	}
	// check candidate block against FSM
	if b.BlockResult, err = b.ValidateProposal(msg.RcBuildHeight, msg.Qc, byzantineEvidence); err != nil {
		b.log.Error(err.Error())
		b.RoundInterrupt()
		return
	}
	// Adopt a validated proposal's later signed timestamp as the shared deadline while leaving the round-zero failure path at 500 ms for invalid or missing proposals.
	if b.usesDeterministicProposers() {
		b.extendRoundDeadlineFromProposal(msg.Qc.Block)
	}
	// Store the proposal data to enforce consistency during this voting round
	// Note: This is not the same as a `lock`, since a `lock` would keep the data even after the round changes
	b.Block, b.Results = msg.Qc.Block, msg.Qc.Results
	b.ByzantineEvidence = byzantineEvidence // BE stored in case of round interrupt and replicas locked on a proposal with BE
	// start the VDF service on this block hash
	if err := b.RunVDF(b.GetBlockHash()); err != nil {
		b.log.Errorf("RunVDF() failed with error, %s", err.Error())
	}
	// send vote to the proposer
	b.SendToProposer(&Message{
		Qc: &QC{ // NOTE: Replicas use the QC to communicate important information so that it's aggregable by the Leader
			Header:      b.View.Copy(),
			BlockHash:   b.GetBlockHash(),
			ResultsHash: b.Results.Hash(),
			ProposerKey: b.ProposerKey,
		},
	})
}

// extendRoundDeadlineFromProposal() adopts a locally produced or live-validated proposal timestamp when construction moves beyond the nominal round.
func (b *BFT) extendRoundDeadlineFromProposal(blockBytes []byte) {
	timestamp, err := proposalTimestamp(blockBytes)
	if err != nil {
		return
	}
	proposalTime := time.UnixMicro(int64(timestamp))
	if !proposalTime.After(b.roundDeadline) {
		return
	}
	b.roundDeadline = proposalTime
	b.SetWaitTimers(time.Until(b.roundDeadline))
}

// proposalTimestamp() decodes and returns a proposal block's timestamp.
func proposalTimestamp(blockBytes []byte) (uint64, lib.ErrorI) {
	block := new(lib.Block)
	if err := lib.Unmarshal(blockBytes, block); err != nil {
		return 0, err
	}
	if block.BlockHeader == nil {
		return 0, lib.ErrNilBlockHeader()
	}
	return block.BlockHeader.Time, nil
}

// StartPrecommitPhase() begins the PrecommitPhase after the PROPOSE-VOTE phase timeout
// PRECOMMIT PHASE:
// - Leader reviews the collected Replica PROPOSE votes (votes signing off on the validity of the Leader's Proposal)
//   - Aggregates the signatures from the Replicas to form a +2/3 threshold multi-signature
//
// - Leader creates a PRECOMMIT message with the Proposal hashes and justifies the message with the +2/3 threshold multi-signature
func (b *BFT) StartPrecommitPhase() {
	b.log.Info(b.View.ToString())
	if !b.SelfIsProposer() {
		return
	}
	// get the VoteSet and aggregate signature that has +2/3 majority (by voting power) signatures from Replicas
	vote, as, err := b.GetMajorityVote()
	if err != nil {
		b.log.Error(err.Error())
		b.RoundInterrupt()
		return
	}
	// send PRECOMMIT msg to Replicas
	b.SendToReplicas(b.ValidatorSet, &Message{
		Header: b.Copy(),
		Qc: &QC{
			Header:      vote.Qc.Header,   // vote view
			BlockHash:   b.GetBlockHash(), // vote block payload
			ResultsHash: b.Results.Hash(), // vote certificate results payload
			ProposerKey: b.ProposerKey,
			Signature:   as,
		},
		RcBuildHeight: b.RCBuildHeight,
	})
}

// StartPrecommitVotePhase() begins the Precommit vote after the PRECOMMIT phase timeout
// PRECOMMIT-VOTE PHASE:
// - Replica reviews the message from the Leader by validating the justification (+2/3 multi-sig) proving that +2/3rds of Replicas approved the Proposal
// - Replica `Locks` on the Proposal to protect those who may commit as a consequence of providing the aggregable signature
// - Replicas send a signed (aggregable) PROPOSE vote to the Leader
func (b *BFT) StartPrecommitVotePhase() {
	b.log.Info(b.View.ToString())
	msg := b.GetProposal()
	if msg == nil {
		b.log.Warn("no valid message received from Proposer")
		b.RoundInterrupt()
		return
	}
	// validate the proposer and proposal against local variables
	if interrupt := b.CheckProposerAndProposal(msg); interrupt {
		b.RoundInterrupt()
		return
	}
	// `lock` on the proposal (only by satisfying the SAFE-NODE-PREDICATE or COMMIT can this node unlock)
	b.HighQC = msg.Qc
	b.RCBuildHeight = msg.RcBuildHeight
	b.HighQC.Block = b.Block
	b.HighQC.Results = b.Results
	b.log.Infof("🔒 Locked on proposal %s", lib.BytesToTruncatedString(b.HighQC.BlockHash))
	// send vote to the proposer
	b.SendToProposer(&Message{
		Qc: &QC{ // NOTE: Replicas use the QC to communicate important information so that it's aggregable by the Leader
			Header:      b.View.Copy(),
			BlockHash:   b.GetBlockHash(),
			ResultsHash: b.Results.Hash(),
			ProposerKey: b.ProposerKey,
		},
	})
}

// StartCommitPhase() begins the Commit after the PRECOMMIT-VOTE phase timeout
// COMMIT PHASE:
// - Leader reviews the collected Replica PRECOMMIT votes (votes signing off on the validity of the Leader's Proposal)
//   - Aggregates the signatures from the Replicas to form a +2/3 threshold multi-signature
//
// - Leader creates a COMMIT message with the Proposal hashes and justifies the message with the +2/3 threshold multi-signature
func (b *BFT) StartCommitPhase() {
	b.log.Info(b.View.ToString())
	if !b.SelfIsProposer() {
		return
	}
	var timestamp uint64
	if b.usesDeterministicProposers() {
		// Use the agreed block timestamp as the next-height pacing anchor.
		var err lib.ErrorI
		timestamp, err = proposalTimestamp(b.Block)
		if err != nil {
			b.log.Error(err.Error())
			b.RoundInterrupt()
			return
		}
	} else {
		timestamp = uint64(time.Now().Add(b.WaitTime(Commit, b.Round)).UnixMicro())
	}
	// get the VoteSet and aggregate signature that has +2/3 majority (by voting power) signatures from Replicas
	vote, as, err := b.GetMajorityVote()
	if err != nil {
		b.log.Error(err.Error())
		b.RoundInterrupt()
		return
	}
	// SEND MSG TO REPLICAS
	b.SendToReplicas(b.ValidatorSet, &Message{
		Header: b.Copy(), // header
		Qc: &QC{
			Header:      vote.Qc.Header,   // vote view
			BlockHash:   b.GetBlockHash(), // vote block payload
			ResultsHash: b.Results.Hash(), // vote certificate results payload
			ProposerKey: b.ProposerKey,
			Signature:   as,
		},
		Timestamp: timestamp,
	})
}

// StartCommitProcessPhase() begins the COMMIT-PROCESS phase after the COMMIT phase timeout
// COMMIT-PROCESS PHASE:
// - Replica reviews the message from the Leader by validating the justification (+2/3 multi-sig) proving that +2/3rds of Replicas are locked on the Proposal
// - Replica clears Byzantine Evidence
// - Replica gossips the Quorum Certificate message to Peers
// - If Leader, send the Proposal (reward) Transaction
func (b *BFT) StartCommitProcessPhase() {
	b.log.Info(b.View.ToString())
	msg := b.GetProposal()
	if msg == nil {
		b.log.Warn("no valid message received from Proposer")
		b.RoundInterrupt()
		return
	}
	// validate proposer and proposal against local variables
	if interrupt := b.CheckProposerAndProposal(msg); interrupt {
		b.RoundInterrupt()
		return
	}
	timestamp := msg.Timestamp
	if b.usesDeterministicProposers() {
		var err lib.ErrorI
		timestamp, err = proposalTimestamp(b.Block)
		if err != nil {
			b.log.Error(err.Error())
			b.RoundInterrupt()
			return
		}
		if wait := time.Until(time.UnixMicro(int64(timestamp))); wait > 0 {
			b.SetWaitTimers(wait)
			return
		}
	}
	msg.Qc.Block, msg.Qc.Results = b.Block, b.Results
	// preset the Byzantine Evidence for the next height
	b.ByzantineEvidence = &ByzantineEvidence{
		DSE: b.GetLocalDSE(),
	}
	// non-blocking
	go func() {
		// send the block to self for committing
		b.SelfSendBlock(msg.Qc, timestamp)
		if !b.usesDeterministicProposers() {
			<-time.After(time.Duration(b.Config.CommitTimeoutMS) * time.Millisecond)
		}
		// Gossip the finalized block immediately so a replica that missed the live COMMIT can catch up before the next deadline.
		b.GossipBlock(msg.Qc, b.PublicKey, timestamp)
	}()
}

// RoundInterrupt() begins the ROUND-INTERRUPT phase after any phase errors
// ROUND-INTERRUPT:
// - Replica sends current View message to other replicas (Pacemaker vote)
func (b *BFT) RoundInterrupt() {
	deterministic := b.usesDeterministicProposers()
	if !deterministic {
		b.Config.RoundInterruptTimeoutMS = b.msLeftInRound()
		b.log.Warnf("Starting next round in %.2f secs", (time.Duration(b.Config.RoundInterruptTimeoutMS) * time.Millisecond).Seconds())
	} else if !b.roundDeadline.IsZero() {
		if wait := time.Until(b.roundDeadline); wait > 0 {
			b.log.Warnf("Round %d failed; preserving coordinated deadline in %.2f secs", b.Round, wait.Seconds())
			b.SetWaitTimers(wait)
			return
		}
		b.log.Warnf("Round %d deadline reached; broadcasting timeout vote", b.Round)
	}
	_ = b.VDFService.Finish() // stop VDF service because the block hash that was being used as a seed will change
	b.Phase = RoundInterrupt
	b.phase.Store(int32(b.Phase))
	b.BlockResult = nil
	b.VDFCache = []*Message{}
	b.ResetFSM()
	if deterministic {
		// Keep relaying the highest timeout certificate so an advanced validator does not strand peers that missed one of its votes.
		if round, ok := b.TimeoutQuorumRound(); ok {
			b.GossipTimeoutQuorum(round)
		}
	}
	// send pacemaker message
	b.SendToReplicas(b.ValidatorSet, &Message{
		Qc: &lib.QuorumCertificate{
			Header: b.View.Copy(),
		},
	})
	if deterministic {
		// Re-broadcast while waiting for a timeout quorum; this timer never advances the round by itself.
		b.SetWaitTimers(b.WaitTime(RoundInterrupt, b.Round))
	}
}

// Pacemaker() begins the Pacemaker process after ROUND-INTERRUPT timeout occurs
// - joins the highest round supported by more than one third of voting power
func (b *BFT) Pacemaker() bool {
	b.log.Info(b.View.ToString())
	b.NewRound(false)
	// if +1/3rd Round is larger than local Round - advance to the +1/3rd Round to better join the Majority
	if pacemakerRound, ok := b.TimeoutCatchUpRound(); ok && pacemakerRound > b.Round {
		b.log.Infof("Pacemaker peers set round: %d", pacemakerRound)
		b.Round = pacemakerRound
		b.round.Store(b.Round)
	}
	return true
}

// ScheduleForceRound enters the exact target round at the requested time while the caller holds the Controller lock.
func (b *BFT) ScheduleForceRound(round uint64, at time.Time, timeoutRound *uint64) error {
	if round <= b.Round {
		return fmt.Errorf("target round %d must be greater than current round %d", round, b.Round)
	}
	b.forcedRound = round
	b.forcedRoundAt = at
	b.forcedTimeoutRound = timeoutRound
	b.log.Warnf("Scheduled forced consensus round %d at %s", round, at.Format(time.RFC3339Nano))
	lib.ResetTimer(b.forceRoundTimer, time.Until(at))
	return nil
}

// applyForcedRound() handles the administrative recovery timer independently of the normal phase timer.
func (b *BFT) applyForcedRound() {
	round := b.forcedRound
	if round == 0 {
		return
	}
	if wait := time.Until(b.forcedRoundAt); wait > 0 {
		lib.ResetTimer(b.forceRoundTimer, wait)
		return
	}
	b.forcedRound = 0
	if round <= b.Round {
		b.forcedTimeoutRound = nil
		return
	}
	if b.usesDeterministicProposers() {
		timeoutRound := round
		if b.forcedTimeoutRound != nil {
			timeoutRound = *b.forcedTimeoutRound
		}
		// Re-anchor deadlines at the shared activation time while keeping the actual round and requested timeout backoff indices separate.
		b.BFTStartTime = b.forcedRoundAt
		b.roundScheduleStart = round
		b.timeoutScheduleStart = timeoutRound
	}
	b.log.Warnf("Forced consensus round to %d", round)
	b.EnterRound(round)
}

// PacemakerMessages is a collection of 'View' messages keyed by each Replica's public key
// These messages help Replicas synchronize their Rounds more effectively during periods of instability or failure
type PacemakerMessages map[string]*Message // [ public_key_string ] -> View message

const maxPacemakerMessagesPerSigner = 2

// AddPacemakerMessage() adds the 'View' message to the list (keyed by public key string)
func (b *BFT) AddPacemakerMessage(msg *Message) (err lib.ErrorI) {
	b.Controller.Lock()
	defer b.Controller.Unlock()
	key := lib.BytesToString(msg.Signature.PublicKey)
	if b.usesDeterministicProposers() {
		key = fmt.Sprintf("%d/%s", msg.Qc.Header.Round, key)
	}
	b.PacemakerMessages[key] = msg
	if b.usesDeterministicProposers() {
		// Retain each signer's two newest authenticated timeout votes to support catch-up and relay the preceding certificate with bounded memory.
		oldestKey, oldestRound, count := key, msg.Qc.Header.Round, 0
		for storedKey, stored := range b.PacemakerMessages {
			if !bytes.Equal(stored.Signature.PublicKey, msg.Signature.PublicKey) {
				continue
			}
			count++
			if stored.Qc.Header.Round < oldestRound {
				oldestKey, oldestRound = storedKey, stored.Qc.Header.Round
			}
		}
		if count > maxPacemakerMessagesPerSigner {
			delete(b.PacemakerMessages, oldestKey)
		}
	}
	b.SignalPhaseAdvance()
	return
}

// TimeoutQuorumRound() returns the highest exact round with timeout messages signed by +2/3 of voting power.
func (b *BFT) TimeoutQuorumRound() (uint64, bool) {
	powerByRound := make(map[uint64]uint64)
	for _, msg := range b.PacemakerMessages {
		validator, err := b.ValidatorSet.GetValidator(msg.Signature.PublicKey)
		if err != nil {
			continue
		}
		round := msg.Qc.Header.Round
		powerByRound[round] += validator.VotingPower
	}
	highest, found := uint64(0), false
	for round, power := range powerByRound {
		if power >= b.ValidatorSet.MinimumMaj23 && (!found || round > highest) {
			highest, found = round, true
		}
	}
	return highest, found
}

// TimeoutCatchUpRound() returns the highest round supported by more than one third of voting power at that round or above, counting each signer once.
func (b *BFT) TimeoutCatchUpRound() (uint64, bool) {
	messages := make([]*Message, 0, len(b.PacemakerMessages))
	for _, msg := range b.PacemakerMessages {
		messages = append(messages, msg)
	}
	sort.Slice(messages, func(i, j int) bool { return messages[i].Qc.Header.Round > messages[j].Qc.Header.Round })
	seen := make(map[string]struct{}, len(messages))
	var power uint64
	for _, msg := range messages {
		signer := lib.BytesToString(msg.Signature.PublicKey)
		if _, ok := seen[signer]; ok {
			continue
		}
		validator, err := b.ValidatorSet.GetValidator(msg.Signature.PublicKey)
		if err != nil {
			continue
		}
		seen[signer] = struct{}{}
		power += validator.VotingPower
		if power > b.ValidatorSet.TotalPower/3 {
			return msg.Qc.Header.Round, true
		}
	}
	return 0, false
}

// GossipTimeoutQuorum() relays the validated signed votes in an exact-round timeout certificate so lagging replicas can verify the same quorum.
func (b *BFT) GossipTimeoutQuorum(round uint64) {
	for _, msg := range b.PacemakerMessages {
		if msg.Qc.Header.Round == round {
			b.GossipConsensus(msg, nil)
		}
	}
}

// PhaseHas23Maj() returns true if the node received enough messages to optimistically move forward
func (b *BFT) PhaseHas23Maj() bool {
	deterministic := b.usesDeterministicProposers()
	switch b.Phase {
	case RoundInterrupt:
		if !deterministic {
			return false
		}
		round, ok := b.TimeoutQuorumRound()
		return ok && round >= b.Round
	case ElectionVote:
		return !deterministic && b.GetProposal() != nil
	case ProposeVote, PrecommitVote, CommitProcess:
		return b.GetProposal() != nil
	case Propose, Precommit, Commit:
		if deterministic && b.Phase == Propose && b.Round == 0 && !b.roundZeroNewView && b.SelfIsProposer() && b.getProposalAtPhase(b.Round, Propose) == nil {
			return true
		}
		_, _, err := b.GetMajorityVote()
		if err == nil {
			return true
		}
		// Let a replica cross a no-op leader phase immediately when it has already received the leader's message.
		return deterministic && b.getProposalAtPhase(b.Round, b.Phase) != nil
	}
	return false
}

// CheckProposerAndProposal() ensures the Leader message has the correct sender public key and correct ProposalHash
func (b *BFT) CheckProposerAndProposal(msg *Message) (interrupt bool) {
	// confirm is expected proposer
	if !b.IsProposer(msg.Signature.PublicKey) {
		b.log.Error(lib.ErrInvalidProposerPubKey(b.ProposerKey).Error())
		return true
	}

	// confirm is expected proposal
	if !bytes.Equal(b.GetBlockHash(), msg.Qc.BlockHash) || !bytes.Equal(b.Results.Hash(), msg.Qc.ResultsHash) {
		b.log.Error(ErrMismatchedProposals().Error())
		return true
	}
	return
}

// NewRound() initializes the VoteSet and Proposals cache for the next round
// - increments the round count if not NewHeight (goes to Round 0)
func (b *BFT) NewRound(newHeight bool) {
	if newHeight {
		b.Round = 0
	} else {
		b.Round++
		// defensive: clear byzantine evidence
		b.ByzantineEvidence = &ByzantineEvidence{DSE: DoubleSignEvidences{}}
	}
	b.round.Store(b.Round)
	b.RefreshRootChainInfo()
	// reset ProposerKey, Proposal, and Sortition data
	b.ProposerKey = nil
	b.Block, b.BlockHash, b.Results = nil, nil, nil
	b.SortitionData = nil
	b.VDFCache = []*Message{}
}

// SetHeightAnchor() records the last finalized block's authenticated timestamp as the common anchor for new-height round deadlines.
func (b *BFT) SetHeightAnchor(anchor time.Time) {
	if anchor.IsZero() {
		anchor = time.Now()
	}
	b.BFTStartTime = anchor
	b.roundScheduleStart = 0
	b.timeoutScheduleStart = 0
}

// RoundDeadline() returns the round's absolute end using 1, 3, 5, ... target intervals from the finalized timestamp or coordinated recovery time.
func (b *BFT) RoundDeadline(round uint64) time.Time {
	if round < b.roundScheduleStart {
		return b.BFTStartTime
	}
	units := roundScheduleUnits(b.timeoutScheduleStart, round-b.roundScheduleStart)
	interval := b.Config.ConsensusConfig.RoundRobinBlockInterval()
	if maxUnits := uint64(math.MaxInt64) / uint64(interval); units > maxUnits {
		units = maxUnits
	}
	return b.BFTStartTime.Add(time.Duration(units) * interval)
}

// roundScheduleUnits() returns cumulative 1, 3, 5, ... target intervals from the starting backoff level through step without overflowing.
func roundScheduleUnits(start, step uint64) uint64 {
	const maxIndex uint64 = 100_000
	if start >= maxIndex {
		start = maxIndex - 1
	}
	end := maxIndex
	if step < maxIndex-start-1 {
		end = start + step + 1
	}
	return end*end - start*start
}

// StartRound() enters the locally derived proposer's phase directly, sending a new-view vote first for later rounds and lock-preserving committee resets.
func (b *BFT) StartRound() {
	if !b.usesDeterministicProposers() {
		b.Phase = Election
		b.phase.Store(int32(b.Phase))
		b.SetWaitTimers(b.WaitTime(Election, b.Round))
		return
	}
	b.Phase = Propose
	b.phase.Store(int32(b.Phase))
	b.roundDeadline = b.RoundDeadline(b.Round)
	b.SetWaitTimers(time.Until(b.roundDeadline))
	if !b.selectDeterministicProposer() {
		return
	}
	if b.Round != 0 || b.roundZeroNewView {
		b.SendNewView()
	} else if b.SelfIsProposer() {
		b.SignalPhaseAdvance()
	}
}

// EnterRound() joins an exact round selected by a timeout certificate or authenticated higher-round catch-up evidence.
func (b *BFT) EnterRound(round uint64) {
	if round <= b.Round {
		return
	}
	b.Round = round - 1
	b.NewRound(false)
	b.StartRound()
}

// SendNewView() forwards locks and evidence to the deterministic proposer using the ElectionVote enum retained for wire compatibility.
func (b *BFT) SendNewView() {
	header := b.View.Copy()
	header.Phase = ElectionVote
	b.SendToProposer(&Message{
		Qc: &QC{
			Header:      header,
			ProposerKey: b.ProposerKey,
		},
		HighQc:                 b.HighQC,
		LastDoubleSignEvidence: b.ByzantineEvidence.DSE.Evidence,
		RcBuildHeight:          b.RCBuildHeight,
	})
}

// RefreshRootChainInfo() updates the cached root chain info with the active (pinned) root height
func (b *BFT) RefreshRootChainInfo() {
	// Target-chain height is independent of the root-chain committee snapshot.
	b.Height = b.Controller.ChainHeight()
	rootHeight, _ := b.Controller.ActiveRootHeight()
	// Load the full root-chain snapshot before publishing it so a transient RPC failure cannot erase or mislabel the last authenticated snapshot.
	validatorSet, err := b.Controller.LoadCommittee(b.LoadRootChainId(b.Height), rootHeight)
	if err != nil {
		b.log.Errorf("LoadCommittee() failed with err: %s", err.Error())
		return
	}
	committeeData, err := b.Controller.LoadCommitteeData()
	if err != nil {
		b.log.Errorf("LoadCommitteeData() failed with err: %s", err.Error())
		return
	}
	b.RootHeight = rootHeight
	b.ValidatorSet = validatorSet
	b.CommitteeData = committeeData
}

// NewHeight() initializes / resets consensus variables preparing for the NewHeight
func (b *BFT) NewHeight(keepLocks ...bool) {
	keepLock := len(keepLocks) != 0 && keepLocks[0]
	// A force-round recovery is scoped to the height on which it was requested.
	b.forcedRound = 0
	b.forcedTimeoutRound = nil
	lib.StopTimer(b.forceRoundTimer)
	b.roundScheduleStart = 0
	b.timeoutScheduleStart = 0
	b.roundZeroNewView = keepLock
	// reset VotesForHeight
	b.Votes = make(VotesForHeight)
	// reset PacemakerMessages
	b.PacemakerMessages = make(PacemakerMessages)
	// initialize Round 0
	b.NewRound(true)
	// reset ProposalsForHeight (after NewRound so the root height of the new view is loaded)
	b.ProposalsResetForNewCommittee(b.RootHeight)
	// Deterministic mode enters PROPOSE directly while legacy mode retains the VRF election protocol.
	b.Phase = Election
	if b.usesDeterministicProposers() {
		b.Phase = Propose
	}
	b.phase.Store(int32(b.Phase))
	// if resetting due to new Canopy Block and Validator Set then KeepLocks
	// - protecting any who may have committed against attacks like malicious proposers from withholding
	// COMMIT_MSG and sending it after the next block is produces
	if !keepLock {
		// fully reset the proposals
		b.Proposals = make(ProposalsForHeight)
		// reset PartialQCs
		b.PartialQCs = make(PartialQCs)
		b.HighQC = nil
		b.RCBuildHeight = 0
	}
}

// SafeNode is the codified Hotstuff SafeNodePredicate:
// - Protects replicas who may have committed to a previous value by locking on that value when signing a Precommit Message
// - May unlock if new proposer:
//   - SAFETY: uses the same value the replica is locked on (safe because it will match the value that may have been committed by others)
//   - LIVENESS: uses a lock with a higher round (safe because replica is convinced no other replica committed to their locked value as +2/3rds locked on a higher round)
func (b *BFT) SafeNode(msg *Message) lib.ErrorI {
	if msg == nil || msg.Qc == nil || msg.HighQc == nil {
		return ErrNoSafeNodeJustification()
	}
	// ensure the messages' HighQC justifies its proposal (should have the same hashes)
	if !bytes.Equal(b.BlockToHash(msg.Qc.Block), msg.HighQc.BlockHash) || !bytes.Equal(msg.Qc.Results.Hash(), msg.HighQc.ResultsHash) {
		return ErrMismatchedProposals()
	}
	// if the hashes of the Locked proposal is the same as the Leader's message
	if bytes.Equal(b.HighQC.BlockHash, msg.HighQc.BlockHash) && bytes.Equal(b.HighQC.ResultsHash, msg.HighQc.ResultsHash) {
		b.log.Infof("Proposal %s satisfied the safe node predicate with SAFETY", lib.BytesToTruncatedString(b.HighQC.BlockHash))
		return nil // SAFETY (SAME PROPOSAL AS LOCKED)
	}
	// if the view of the Locked proposal is older than the Leader's message
	if msg.HighQc.Header.Round > b.HighQC.Header.Round {
		b.log.Infof("Proposal %s satisfied the safe node predicate with LIVENESS", lib.BytesToTruncatedString(b.HighQC.BlockHash))
		return nil // LIVENESS (HIGHER ROUND v COMMITTEE THAN LOCKED)
	}
	return ErrFailedSafeNodePredicate()
}

// SetTimerForNextPhase() calculates the wait time for a specific phase/Round, resets the Phase wait timer
func (b *BFT) SetTimerForNextPhase(processTime time.Duration) {
	if !b.usesDeterministicProposers() {
		waitTime := b.WaitTime(b.Phase, b.Round)
		switch b.Phase {
		default:
			b.Phase++
		case CommitProcess:
			return
		case Pacemaker:
			b.Phase = Election
		}
		b.phase.Store(int32(b.Phase))
		b.SetWaitTimers(waitTime, processTime)
		return
	}
	switch b.Phase {
	default:
		b.Phase++
	case CommitProcess:
		return // don't set a timer
	case RoundInterrupt:
		return
	case Pacemaker:
		// Retain compatibility for administrative forced rounds; normal round changes enter StartRound directly from a timeout quorum.
		b.Phase = Propose
	}
	b.phase.Store(int32(b.Phase))
	// Successful messages advance phases optimistically, but every phase in a round shares one absolute failure deadline.
	b.SetWaitTimers(time.Until(b.roundDeadline))
}

// WaitTime() returns the wait time (wait and receive consensus messages) for a specific Phase.Round
func (b *BFT) WaitTime(phase Phase, round uint64) (waitTime time.Duration) {
	if b.forcedRound == 0 && b.forcedTimeoutRound != nil {
		round = *b.forcedTimeoutRound
	}
	switch phase {
	case Election:
		waitTime = b.waitTime(b.Config.ElectionTimeoutMS, round)
	case ElectionVote:
		waitTime = b.waitTime(b.Config.ElectionVoteTimeoutMS, round)
	case Propose:
		waitTime = b.waitTime(b.Config.ProposeTimeoutMS, round)
	case ProposeVote:
		waitTime = b.waitTime(b.Config.ProposeVoteTimeoutMS, round)
	case Precommit:
		waitTime = b.waitTime(b.Config.PrecommitTimeoutMS, round)
	case PrecommitVote:
		waitTime = b.waitTime(b.Config.PrecommitVoteTimeoutMS, round)
	case Commit:
		waitTime = b.waitTime(b.Config.CommitTimeoutMS, round)
	case CommitProcess:
		// arbitrarily sleep for 1 minute -- the BFT should be reset by an inbound block
		waitTime = b.waitTime(60000, round)
	case RoundInterrupt:
		// Give replicas a configured window to exchange pacemaker votes before entering the next round.
		if b.usesDeterministicProposers() {
			waitTime = b.Config.ConsensusConfig.RoundInterruptTimeout()
		} else {
			waitTime = time.Duration(b.Config.RoundInterruptTimeoutMS) * time.Millisecond
		}
	case Pacemaker:
		waitTime = 0
	}
	return
}

// waitTime() calculates the waiting time for a specific sleepTime configuration and Round number (helper)
func (b *BFT) waitTime(sleepTimeMS int, round uint64) time.Duration {
	return time.Duration(uint64(sleepTimeMS)*(2*round+1)) * time.Millisecond
}

func (b *BFT) msLeftInRound() int {
	remaining := int64(0)
	for phase := b.Phase; phase <= Commit; phase++ {
		remaining += b.WaitTime(phase, b.Round).Milliseconds()
	}
	return int(remaining)
}

// SetWaitTimers resets the shared consensus timer
func (b *BFT) SetWaitTimers(phaseWaitTime time.Duration, processTimes ...time.Duration) {
	if len(processTimes) != 0 && processTimes[0] > 0 && processTimes[0] < phaseWaitTime {
		phaseWaitTime -= processTimes[0]
	}
	b.log.Debugf("Setting consensus timer: %.2f sec", phaseWaitTime.Seconds())
	// set Phase timers to go off in their respective timeouts
	lib.ResetTimer(b.PhaseTimer, phaseWaitTime)
}

// SelfIsPropose() returns true if this node is the Leader
func (b *BFT) SelfIsProposer() bool { return b.IsProposer(b.PublicKey) }

// IsProposer() returns true if specific public key is the expected Leader public key
func (b *BFT) IsProposer(id []byte) bool { return bytes.Equal(id, b.ProposerKey) }

// SelfIsValidator() returns true if this node is part of the ValSet
func (b *BFT) SelfIsValidator() bool {
	selfValidator, _ := b.ValidatorSet.GetValidator(b.PublicKey)
	// if not a validator
	if selfValidator == nil {
		// defensively check to make sure there wasn't a race between
		// NEW_HEIGHT and NEW_COMMITTEE, worst case is extra consensus
		// participation
		b.RefreshRootChainInfo()
		// double check
		selfValidator, _ = b.ValidatorSet.GetValidator(b.PublicKey)
	}
	// return 'self is validator'
	return selfValidator != nil
}

// RunVDF() runs the verifiable delay service
func (b *BFT) RunVDF(seed []byte) (err lib.ErrorI) {
	if !b.Config.RunVDF {
		return
	}
	// if the vdf seed is nil
	if seed == nil {
		// get the vdf seed from disk
		seed, err = b.VDFSeed()
		if err != nil {
			return
		}
	}
	// run the VDF generation
	go b.VDFService.Run(seed)
	return
}

// VDFSeed() generates the seed for the verifiable delay service
func (b *BFT) VDFSeed() ([]byte, lib.ErrorI) {
	lastQuorumCertificate, err := b.LoadCertificate(b.Height - 1)
	if err != nil {
		return nil, err
	}
	if lastQuorumCertificate == nil {
		return nil, lib.ErrEmptyQuorumCertificate()
	}
	return lastQuorumCertificate.BlockHash, nil
}

// VerifyVDF() validates the VDF from a Replica
func (b *BFT) VerifyVDF(vote *Message) (bool, lib.ErrorI) {
	seed, err := b.VDFSeed()
	if err != nil {
		return false, err
	}
	return b.VDFService.VerifyVDF(seed, vote.Vdf), nil
}

// GetBlockHash() retrieves the hash from the block
func (b *BFT) GetBlockHash() (hash []byte) {
	if b.BlockHash == nil {
		b.BlockHash = b.BlockToHash(b.Block)
	}
	return b.BlockHash
}

// BlockToHash() converts block bytes into a hash
func (b *BFT) BlockToHash(blk []byte) (hash []byte) {
	block := new(lib.Block)
	hash, err := block.BytesToBlockHash(blk)
	if err != nil {
		b.log.Errorf("bft.BlockToHash failed: %s", err.Error())
	}
	return
}

// selectHighestVDF validates the previously sent VDFs by replicas and selects the highest valid one
func (b *BFT) selectHighestVDF() (*crypto.VDF, lib.ErrorI) {
	// clean cache upon exit
	defer func() {
		b.VDFCache = []*Message{}
	}()
	// sort the cache by the number of VDF iterations from highest to lowest
	slices.SortFunc(b.VDFCache, func(a, b *Message) int {
		return cmp.Compare(b.Vdf.Iterations, a.Vdf.Iterations)
	})
	for _, vote := range b.VDFCache {
		// validate VDF
		ok, err := b.VerifyVDF(vote)
		if err != nil {
			// b.log.Warnf("failed to Verify VDF by replica %s: %s", lib.BytesToTruncatedString(vote.Signature.PublicKey), err.Error())
			continue
		}
		if !ok {
			continue
		}
		b.log.Infof("Replica %s submitted a highVDF", lib.BytesToTruncatedString(vote.Signature.PublicKey))
		// return the highest valid VDF
		return vote.Vdf, nil
	}
	// exit, no valid VDF found
	return nil, nil
}

// phaseToString() converts the phase object to a human-readable string
func phaseToString(p Phase) string {
	return fmt.Sprintf("%d_%s", p, lib.Phase_name[int32(p)])
}

type (
	// aliases for easy library variable access
	QC     = lib.QuorumCertificate
	Phase  = lib.Phase
	ValSet = lib.ValidatorSet

	// Controller defines the expected parent interface for the BFT structure, providing various callback functions
	// that manage interactions with BFT and other parts of the application like FSM, P2P and Storage
	Controller interface {
		Lock()
		Unlock()
		// ChainHeight returns the height of the target-chain
		ChainHeight() uint64
		// RootChainHeight returns the height of the root-chain
		RootChainHeight() uint64
		// ActiveRootHeight returns the root height whose committee decides the current height and if it's pinned by committed data
		ActiveRootHeight() (rootHeight uint64, pinned bool)
		// CheckRootBuildHeight validates the root build height of a proposal before voting for it
		CheckRootBuildHeight(rcBuildHeight uint64) lib.ErrorI
		// ProduceProposal() as a Leader, create a Proposal in the form of a block and certificate results
		ProduceProposal(be *ByzantineEvidence, vdf *crypto.VDF) (rcBuildHeight uint64, block []byte, results *lib.CertificateResult, err lib.ErrorI)
		// ValidateCertificate() as a Replica, validates the leader proposal
		ValidateProposal(rcBuildHeight uint64, qc *lib.QuorumCertificate, evidence *ByzantineEvidence) (*lib.BlockResult, lib.ErrorI)
		// LoadCertificate() gets the Quorum Certificate from the chainId-> plugin at a certain height
		LoadCertificate(height uint64) (*lib.QuorumCertificate, lib.ErrorI)
		// CommitCertificate() commits a block to persistence
		CommitCertificate(qc *lib.QuorumCertificate, block *lib.Block, blockResult *lib.BlockResult, ts uint64) (err lib.ErrorI)
		// GossipBlock() is a P2P call to gossip a completed Quorum Certificate with a Proposal
		GossipBlock(certificate *lib.QuorumCertificate, sender []byte, timestamp uint64)
		// GossipConsensus() is a P2P call to gossip a completed Quorum Certificate with a Proposal
		GossipConsensus(message *Message, senderPubExclude []byte)
		// SendToSelf() is a P2P call to directly send  a completed Quorum Certificate to self
		SelfSendBlock(qc *lib.QuorumCertificate, timestamp uint64)
		// SendToReplicas() is a P2P call to directly send a Consensus message to all Replicas
		SendToReplicas(replicas lib.ValidatorSet, msg lib.Signable)
		// SendToProposer() is a P2P call to directly send a Consensus message to the Leader
		SendToProposer(msg lib.Signable)
		// LoadRootChainId() returns the unique identifier of the root chain
		LoadRootChainId(height uint64) (rootChainId uint64)
		// IsOwnRoot() returns a boolean if self chain is root
		LoadIsOwnRoot() bool
		// Syncing() returns true if the plugin is currently syncing
		Syncing() *atomic.Bool
		// ResetFSM() resets the finite state machine
		ResetFSM()

		/* root-chain Functionality Below*/

		// SendCertificateResultsTx() is a P2P call that allows a Leader to submit their CertificateResults (reward) transaction
		SendCertificateResultsTx(certificate *lib.QuorumCertificate)
		// LoadCommittee() loads the ValidatorSet operating under ChainId
		LoadCommittee(rootChainId, rootHeight uint64) (lib.ValidatorSet, lib.ErrorI)
		// LoadCommitteeHeightInState() loads the committee information from state as updated by the quorum certificates
		LoadCommitteeData() (*lib.CommitteeData, lib.ErrorI)
		// LoadLastProposers() loads the last Canopy committee proposers for sortition data
		LoadLastProposers(rootHeight uint64) (*lib.Proposers, lib.ErrorI)
		// LoadMinimumEvidenceHeight() loads the Canopy enforced minimum height for valid Byzantine Evidence
		LoadMinimumEvidenceHeight(rootChainId, rootHeight uint64) (*uint64, lib.ErrorI)
		// IsValidDoubleSigner() checks to see if the double signer is valid for this specific height
		IsValidDoubleSigner(rootChainId, rootHeight uint64, address []byte) bool
		// LoadMaxBlockSize() loads the chain enforced maximum block size for valid blocks
		LoadMaxBlockSize() int
	}
)

type ResetBFT struct {
	IsRootChainUpdate bool
	StartTime         time.Time
}

const (
	Election       = lib.Phase_ELECTION
	ElectionVote   = lib.Phase_ELECTION_VOTE
	Propose        = lib.Phase_PROPOSE
	ProposeVote    = lib.Phase_PROPOSE_VOTE
	Precommit      = lib.Phase_PRECOMMIT
	PrecommitVote  = lib.Phase_PRECOMMIT_VOTE
	Commit         = lib.Phase_COMMIT
	CommitProcess  = lib.Phase_COMMIT_PROCESS
	RoundInterrupt = lib.Phase_ROUND_INTERRUPT
	Pacemaker      = lib.Phase_PACEMAKER

	BlockTimeToVDFTargetCoefficient = .50 // how much the commit process time is reduced for VDF processing
)
