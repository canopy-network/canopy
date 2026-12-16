package fsm

import (
	"context"
	"encoding/hex"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/canopy-network/canopy/lib"
	"github.com/canopy-network/canopy/lib/crypto"
)

const (
	QuantumOperatorVersion = 4
	CurrentProtocolVersion = QuantumOperatorVersion
	// PinnedRootHeightProtocolVersion is the protocol version where nested chains pin the committee of the next height
	// to the root build height recorded by the last committed block, instead of resetting on every root chain update
	PinnedRootHeightProtocolVersion = 3
	slowApplyTransactionsThreshold  = 2 * time.Second
	// defaultPluginStateReadLimit bounds plugin range reads when no explicit limit is provided.
	defaultPluginStateReadLimit uint64 = 5000
)

/* This is the 'main' file of the state machine store, with the structure definition and other high level operations */

// StateMachine the core protocol component responsible for maintaining and updating the state of the blockchain as it progresses
// it represents the collective state of all accounts, validators, and other relevant data stored on the blockchain
type StateMachine struct {
	store lib.RWStoreI

	ProtocolVersion    uint64                                  // the version of the protocol this node is running
	NetworkID          uint32                                  // the id of the network this node is configured to be on
	height             uint64                                  // the 'version' of the state based on number of blocks currently on
	totalVDFIterations uint64                                  // the number of 'verifiable delay iterations' in the blockchain up to this version
	slashTracker       *SlashTracker                           // tracks total slashes across multiple blocks
	proposeVoteConfig  GovProposalVoteConfig                   // the configuration of how the state machine behaves with governance proposals
	Config             lib.Config                              // the main configuration as defined by the 'config.json' file
	Metrics            *lib.Metrics                            // the telemetry module
	events             *lib.EventsTracker                      // a simple event tracker for 'per-transaction' events
	log                lib.LoggerI                             // the logger for standard output and debugging
	cache              *cache                                  // the state machine cache
	LastValidatorSet   map[uint64]map[uint64]*lib.ValidatorSet // reference to the last validator set saved in the controller
	Plugin             *lib.Plugin                             // extensible plugin for the FSM
}

type rootCacheStateStore interface {
	IsRootCached() bool
}

// cache is the set of items to be cached used by the state machine
type cache struct {
	accounts           map[uint64]*Account   // cache of accounts accessed
	pools              map[uint64]*Pool      // cache of pools accessed
	feeParams          *FeeParams            // fee params for the current block
	valParams          *ValidatorParams      // validator params for the current block
	rootDexBatch       *lib.DexBatch         // root dex batch
	liveValidators     []*Validator          // private validator cache for the FSM's current height
	sharedValidatorSet uint64                // historical height eligible for insertion into the shared validator cache
	sharedCache        *validatorSharedCache // shared rolling cache of historical validators by height
}

// validatorSharedCache stores historical validator lists for reuse across FSM snapshots
type validatorSharedCache struct {
	sync.RWMutex
	heights []uint64
	sets    map[uint64][]*Validator
}

func newValidatorSharedCache() *validatorSharedCache {
	return &validatorSharedCache{
		sets: make(map[uint64][]*Validator),
	}
}

func newStateMachine(c lib.Config, store lib.StoreI, plugin *lib.Plugin, metrics *lib.Metrics, log lib.LoggerI, sharedCache *validatorSharedCache) (*StateMachine, lib.ErrorI) {
	if sharedCache == nil {
		sharedCache = newValidatorSharedCache()
	}
	// create the state machine object reference
	sm := &StateMachine{
		store:             nil,
		ProtocolVersion:   CurrentProtocolVersion,
		NetworkID:         uint32(c.P2PConfig.NetworkID),
		slashTracker:      NewSlashTracker(),
		proposeVoteConfig: AcceptAllProposals,
		Config:            c,
		Metrics:           metrics,
		Plugin:            plugin,
		log:               log,
		events:            new(lib.EventsTracker),
		cache: &cache{
			accounts:    make(map[uint64]*Account),
			pools:       make(map[uint64]*Pool),
			sharedCache: sharedCache,
		},
	}
	// initialize the state machine
	genesis, err := sm.Initialize(store)
	if err != nil {
		return nil, err
	}
	// if genesis - reset the store
	if genesis {
		sm.Reset()
	}
	// initialize the state machine and exit
	return sm, nil
}

// New() creates a new instance of a StateMachine
func New(c lib.Config, store lib.StoreI, plugin *lib.Plugin, metrics *lib.Metrics, log lib.LoggerI) (*StateMachine, lib.ErrorI) {
	return newStateMachine(c, store, plugin, metrics, log, nil)
}

// Initialize() initializes a StateMachine object using the StoreI
func (s *StateMachine) Initialize(store lib.StoreI) (genesis bool, err lib.ErrorI) {
	// set height to the latest version and store to the passed store
	s.height, s.store = store.Version(), store
	// if height is genesis
	if s.height == 0 {
		// then initialize from a genesis file
		return true, s.NewFromGenesisFile()
	}
	// load the previous block
	blk, e := s.LoadBlock(s.Height() - 1)
	if e != nil {
		if s.height == 1 && strings.Contains(e.Error(), "block not found") {
			return
		}
		return false, e
	}
	// set totalVDFIterations in the state machine
	s.totalVDFIterations = blk.BlockHeader.TotalVdfIterations
	return
}

// ApplyBlock processes a given block, updating the state machine's state accordingly
// The function:
// - executes `BeginBlock`
// - applies all transactions within the block, generating transaction results nad a root hash
// - executes `EndBlock`
// - constructs and returns the block header, and the transaction results
// NOTES:
// - this function may be used to validate 'additional' transactions outside the normal block size as if they were to be included
// - a list of failed transactions are returned
func (s *StateMachine) ApplyBlock(ctx context.Context, b *lib.Block, allowOversize bool) (header *lib.BlockHeader, r *lib.ApplyBlockResults, err lib.ErrorI) {
	// catch in case there's a panic
	defer func() {
		if r := recover(); r != nil {
			s.log.Errorf("panic recovered, err: %s, stack: %s", r, string(debug.Stack()))
			// handle the panic and set the error
			err = lib.ErrPanic()
		}
	}()
	// define vars to track the bytes of the transaction results and the size of a block
	r = new(lib.ApplyBlockResults)
	// cast the store to a StoreI, as only the writable store main 'apply blocks'
	store, ok := s.Store().(lib.StoreI)
	// casting fails, exit with error
	if !ok {
		return nil, nil, ErrWrongStoreType()
	}
	// automated execution at the 'beginning of a block'
	beginBlockStartTime := time.Now()
	events, err := s.BeginBlock()
	if err != nil {
		return nil, nil, err
	}
	if s.Metrics != nil {
		s.Metrics.ApplyBlockBeginTime.Observe(time.Since(beginBlockStartTime).Seconds())
	}
	// add the events from begin block
	r.AddEvent(events...)
	// apply all Transactions in the block
	applyTransactionsStartTime := time.Now()
	if err = s.ApplyTransactions(ctx, b.Transactions, r, allowOversize, b.BlockHeader.LastQuorumCertificate); err != nil {
		return nil, nil, err
	}
	if s.Metrics != nil {
		s.Metrics.ApplyBlockTransactionsTime.Observe(time.Since(applyTransactionsStartTime).Seconds())
	}
	// sub-out transactions for those that succeeded (only useful for mempool application)
	b.Transactions = r.Txs
	// automated execution at the 'ending of a block'
	endBlockStartTime := time.Now()
	events, err = s.EndBlock(b.BlockHeader.ProposerAddress)
	if err != nil {
		return nil, nil, err
	}
	if s.Metrics != nil {
		s.Metrics.ApplyBlockEndTime.Observe(time.Since(endBlockStartTime).Seconds())
	}
	// add the events from end block
	r.AddEvent(events...)
	// load the validator set for the previous height
	lastValidatorSet, _ := s.LoadCommittee(s.Config.ChainId, s.Height()-1)
	// calculate the merkle root of the last validators to maintain validator continuity between blocks (if root)
	lastValidatorRoot, err := lastValidatorSet.ValidatorSet.Root()
	if err != nil {
		return nil, nil, err
	}
	// load the 'next validator set' from the state
	nextValidatorSet, _ := s.LoadCommittee(s.Config.ChainId, s.Height())
	// calculate the merkle root of the next validators to maintain validator continuity between blocks (if root)
	nextValidatorRoot, err := nextValidatorSet.ValidatorSet.Root()
	if err != nil {
		return nil, nil, err
	}
	// calculate the merkle root of the state database to enable consensus on the result of the state after applying the block
	rootWasCached := false
	if cacheAwareStore, ok := store.(rootCacheStateStore); ok {
		rootWasCached = cacheAwareStore.IsRootCached()
	}
	rootStartTime := time.Time{}
	if !rootWasCached {
		rootStartTime = time.Now()
	}
	stateRoot, err := store.Root()
	if err != nil {
		return nil, nil, err
	}
	if !rootStartTime.IsZero() {
		s.Metrics.UpdateFSMApplyBlockRootTime(rootStartTime)
	}
	// The state committed from genesis is version 1, but there is no indexed
	// block yet. Treat the predecessor of the first consensus block as an empty
	// genesis boundary; later heights must always resolve their prior block.
	lastBlock := &lib.BlockResult{BlockHeader: new(lib.BlockHeader)}
	if s.height > 1 {
		lastBlock, err = s.LoadBlock(s.height - 1)
		if err != nil {
			return nil, nil, err
		}
	}
	// get the transaction root
	transactionRoot, err := r.TransactionRoot()
	if err != nil {
		return nil, nil, err
	}
	// generate the block header
	header = &lib.BlockHeader{
		Height:                s.Height(),                                                                   // increment the height
		Hash:                  nil,                                                                          // set hash after
		NetworkId:             s.NetworkID,                                                                  // ensure only applicable for the proper network
		Time:                  b.BlockHeader.Time,                                                           // use the pre-set block time
		NumTxs:                uint64(r.Count),                                                              // set the number of transactions
		TotalTxs:              lastBlock.BlockHeader.TotalTxs + uint64(r.Count),                             // set the total count of transactions
		TotalVdfIterations:    lastBlock.BlockHeader.TotalVdfIterations + b.BlockHeader.Vdf.GetIterations(), // add last total iterations to current iterations
		StateRoot:             stateRoot,                                                                    // set the state root generated from the resulting state of the VDF
		LastBlockHash:         nonEmptyHash(lastBlock.BlockHeader.Hash),                                     // set the last block hash to chain the blocks together
		TransactionRoot:       nonEmptyHash(transactionRoot),                                                // set the transaction root to easily merkle the transactions in a block
		ValidatorRoot:         nonEmptyHash(lastValidatorRoot),                                              // set the last validator root to easily prove the validators who voted on this block
		NextValidatorRoot:     nonEmptyHash(nextValidatorRoot),                                              // set the next validator root to have continuity between validator sets
		ProposerAddress:       b.BlockHeader.ProposerAddress,                                                // set the proposer address
		Vdf:                   b.BlockHeader.Vdf,                                                            // attach the preset vdf proof
		LastQuorumCertificate: b.BlockHeader.LastQuorumCertificate,                                          // attach last quorum certificate (which is validated in the 'compare block headers' func
	}
	// create and set the block hash in the header
	if _, err = header.SetHash(); err != nil {
		return nil, nil, err
	}
	// exit
	return
}

// ApplyTransactions()
// 1. Batch validate signatures for every transaction provided
// 2. Processes all transactions provided against the state machine
// 3. Allows ephemeral 'oversize' transaction processing without applying 'oversize txn' changes to the state
// 4. Returns the following for successful transactions within a block: <results, tx-list, root, count>
// 5. Returns all transactions that failed during processing
func (s *StateMachine) ApplyTransactions(ctx context.Context, txs [][]byte, r *lib.ApplyBlockResults, allowOversize bool, lastQC ...*lib.QuorumCertificate) lib.ErrorI {
	startTime := time.Now()
	// use a map to check for 'same-block' duplicate transactions
	deDuplicator := lib.NewDeDuplicator[string]()
	// threshold-multisig signatures may use different valid signer subsets for the
	// same intent, so track their stable intent IDs separately from envelope hashes.
	multisigIntentDeDuplicator := lib.NewDeDuplicator[[crypto.HashSize]byte]()
	// use a batch verifier for signatures
	batchVerifier := crypto.NewBatchVerifier()
	// get the governance parameter for max block size
	maxBlockSize, err := s.GetMaxBlockSize(lastQC...)
	if err != nil {
		return err
	}
	// keep a map to track transactions that failed 'check'
	failedCheckTxs := map[int]error{}
	// retain stable multisig intent IDs from the successful precheck pass
	multisigIntentIDs := make([][]byte, len(txs))
	// Retain decoded transactions and signer identities so execution does not repeat public-key parsing.
	precheckedTxs := make([]*precheckedTransaction, len(txs))
	// map signature batch indices back to original tx indices
	batchToTxIdx := make([]int, 0, len(txs))
	// first batch validate signatures over the entire set
	checkStartTime := time.Now()
	for i, tx := range txs {
		if ctx.Err() != nil {
			return lib.ErrMempoolStopSignal()
		}
		preCount := batchVerifier.Count()
		// run inexpensive checks before batching signatures to avoid wasted crypto while preserving execution precheck semantics without state changes.
		checkStore := s.Store().(lib.StoreI)
		checkTxn, e := s.TxnWrap()
		if e != nil {
			return e
		}
		checkResult, checkErr := s.CheckTx(tx, "", batchVerifier)
		checkTxn.Discard()
		s.SetStore(checkStore)
		if checkErr != nil {
			failedCheckTxs[i] = checkErr
		} else {
			precheckedTxs[i] = &precheckedTransaction{transaction: checkResult.tx, sender: checkResult.sender}
			intentID, intentErr := checkResult.tx.GetMultisigIntentID()
			if intentErr != nil {
				failedCheckTxs[i] = intentErr
			} else {
				multisigIntentIDs[i] = intentID
			}
		}
		postCount := batchVerifier.Count()
		for j := preCount; j < postCount; j++ {
			batchToTxIdx = append(batchToTxIdx, i)
		}
	}
	checkDuration := time.Since(checkStartTime)
	if s.Metrics != nil {
		s.Metrics.ApplyTxsCheckTime.Observe(checkDuration.Seconds())
	}
	// execute batch verification of the signatures in the block
	if ctx.Err() != nil {
		return lib.ErrMempoolStopSignal()
	}
	batchVerifyStartTime := time.Now()
	for _, failedIdx := range batchVerifier.Verify() {
		if failedIdx < 0 || failedIdx >= len(batchToTxIdx) {
			return ErrInvalidSignature()
		}
		failedCheckTxs[batchToTxIdx[failedIdx]] = ErrInvalidSignature()
	}
	batchVerifyDuration := time.Since(batchVerifyStartTime)
	if s.Metrics != nil {
		s.Metrics.ApplyTxsBatchVerifyTime.Observe(batchVerifyDuration.Seconds())
	}
	// set the store back to the original at the end of processing
	originalStore := s.Store().(lib.StoreI)
	defer s.SetStore(originalStore)
	// create a variable to track if the block is over size
	var oversize bool
	var executeDuration, flushDuration time.Duration
	// iterates over each transaction in the block
	for i, tx := range txs {
		// if interrupt signal
		if ctx.Err() != nil {
			return lib.ErrMempoolStopSignal()
		}
		// if already failed check tx or signature
		if e, found := failedCheckTxs[i]; found {
			r.AddFailed(lib.NewFailedTx(tx, e))
			continue
		}
		// calculate the hash of the transaction and convert it to a hex string
		hashString := crypto.HashString(tx)
		// check if the transaction is a 'same block' duplicate
		if found := deDuplicator.Found(hashString); found {
			return lib.ErrDuplicateTx(hashString)
		}
		// reject alternate valid signature envelopes for the same multisig intent
		if intentID := multisigIntentIDs[i]; len(intentID) != 0 {
			var intentKey [crypto.HashSize]byte
			copy(intentKey[:], intentID)
			if found := multisigIntentDeDuplicator.Found(intentKey); found {
				duplicateErr := lib.ErrDuplicateTx(lib.BytesToString(intentID))
				if allowOversize {
					r.AddFailed(lib.NewFailedTx(tx, duplicateErr))
					continue
				}
				return duplicateErr
			}
		}
		// get the tx size
		txSize := uint64(len(tx))
		// if the max block size is exceeded and we're not yet marked as 'oversize'
		if txSize+r.BlockSize > maxBlockSize && !oversize {
			// if validating a block - oversize shouldn't happen
			if !allowOversize {
				return ErrMaxBlockSize()
			}
			// set oversize to 'true'
			oversize = true
			// wrap the store in a 'database transaction' to rollback all the 'oversize transactions'
			if _, e := s.TxnWrap(); e != nil {
				return e
			}
		}
		// get the store from the state machine, it may be the original or a wrapped 'txn' if processing oversize transactions
		currentStore := s.Store().(lib.StoreI)
		// snapshot trackers that must not persist across failed transactions
		preTxSlashTracker := s.slashTracker.Clone()
		// wrap the store in a 'database transaction' in case a rollback to the previous valid transaction is needed
		txn, e := s.TxnWrap()
		if e != nil {
			return e
		}
		// apply the tx to the state machine, generating a transaction result
		executeStartTime := time.Now()
		result, events, e := s.applyTransaction(uint64(r.Count), tx, hashString, crypto.NewBatchVerifier(true), precheckedTxs[i])
		executeDuration += time.Since(executeStartTime)
		if e != nil {
			// add to the failed list
			r.AddFailed(lib.NewFailedTx(tx, e))
			// discard the FSM cache
			s.ResetCaches()
			// clear any events accumulated for the failed transaction to avoid leaking them to subsequent txs
			s.events.Reset()
			// restore slash tracker to its pre-transaction state
			s.slashTracker = preTxSlashTracker
			//txn.Discard()
			s.SetStore(currentStore)
			continue
		} else {
			// write the transaction to the underlying store
			flushStartTime := time.Now()
			if err = txn.Flush(); err != nil {
				return err
			}
			flushDuration += time.Since(flushStartTime)
			s.SetStore(currentStore)
		}
		// encode the result to bytes
		txResultBz, e := lib.Marshal(result)
		if e != nil {
			return e
		}
		r.Add(tx, txResultBz, result, events, oversize)
	}
	// update metrics
	s.Metrics.UpdateLargestTxSize(r.LargestTx)
	if s.Metrics != nil {
		s.Metrics.ApplyTxsExecuteTime.Observe(executeDuration.Seconds())
		s.Metrics.ApplyTxsFlushTime.Observe(flushDuration.Seconds())
	}
	totalDuration := time.Since(startTime)
	if totalDuration >= slowApplyTransactionsThreshold {
		s.log.Warnf("Slow ApplyTransactions height=%d txs=%d failed=%d oversized=%d check=%s batch_verify=%s execute=%s flush=%s total=%s",
			s.Height(), len(txs), len(r.Failed), len(r.Oversized), checkDuration, batchVerifyDuration, executeDuration, flushDuration, totalDuration)
	}
	// return and exit
	return err
}

// TimeMachine() creates a new StateMachine instance representing the blockchain state at a specified block height, allowing for a read-only view of the past state
func (s *StateMachine) TimeMachine(height uint64) (*StateMachine, lib.ErrorI) {
	// if height is zero, use the 'latest' height
	if height == 0 || height > s.height {
		height = s.height
	}
	// don't try to create a NewReadOnly with height 0 as it'll panic
	if height == 0 {
		// return the original state machine
		return s, nil
	}
	// ensure the store is the proper type to allow historical views
	store, ok := s.store.(lib.StoreI)
	if !ok {
		return nil, ErrWrongStoreType()
	}
	// create a NewReadOnly store at the specific height
	heightStore, err := store.NewReadOnly(height)
	if err != nil {
		return nil, err
	}
	// initialize a new state machine
	historicalFSM, err := newStateMachine(s.Config, heightStore, s.Plugin, s.Metrics, s.log, s.cache.sharedCache)
	if err != nil {
		return nil, err
	}
	if height < s.height && s.cache.sharedCache != nil {
		s.cache.sharedCache.RLock()
		// set the live validators using the historical cache
		if validators, ok := s.cache.sharedCache.sets[height]; ok {
			historicalFSM.cache.liveValidators = validators
		} else {
			// defer insertion until first validator access to avoid unnecessary historical scans
			historicalFSM.cache.sharedValidatorSet = height
		}
		s.cache.sharedCache.RUnlock()
	}
	return historicalFSM, nil
}

// LoadCommittee() loads the committee validators for a particular committee at a particular height
func (s *StateMachine) LoadCommittee(chainId uint64, height uint64) (lib.ValidatorSet, lib.ErrorI) {
	startTime := time.Now()
	observeStage := func(stage string, stageStartTime time.Time) {
		if s.Metrics != nil {
			s.Metrics.LoadCommitteeStageTime.WithLabelValues(stage).Observe(time.Since(stageStartTime).Seconds())
		}
	}
	defer observeStage("total", startTime)
	// get the historical state at the height
	timeMachineStartTime := time.Now()
	historicalFSM, err := s.TimeMachine(height)
	observeStage("time_machine", timeMachineStartTime)
	if err != nil {
		return lib.ValidatorSet{}, err
	}
	// memory management for the historical FSM call
	defer historicalFSM.Discard()
	// return the 'committee members' (validator set) for that height
	getCommitteeMembersStartTime := time.Now()
	vs, err := historicalFSM.GetCommitteeMembers(chainId)
	observeStage("get_committee_members", getCommitteeMembersStartTime)
	return vs, err
}

// LoadCertificate() loads a quorum certificate (block, results + 2/3rd committee signatures)
func (s *StateMachine) LoadCertificate(height uint64) (*lib.QuorumCertificate, lib.ErrorI) {
	// ensure the 'load height' is not genesis
	if height <= 1 {
		height = 1
	}
	// ensure the store is the proper type to allow indexer actions
	store, ok := s.store.(lib.RIndexerI)
	if !ok {
		return nil, ErrWrongStoreType()
	}
	// load the quorum certificate by height
	return store.GetQCByHeight(height)
}

// LoadCertificateHashesOnly() loads a quorum certificate but nullifies the block
func (s *StateMachine) LoadCertificateHashesOnly(height uint64) (*lib.QuorumCertificate, lib.ErrorI) {
	// ensure the 'load height' is not genesis
	if height <= 1 {
		height = 1
	}
	// load the quorum certificate at a specific height
	qc, err := s.LoadCertificate(height)
	if err != nil {
		return nil, err
	}
	// nullify the block
	qc.Block = nil
	// return the quorum certificate
	return qc, nil
}

// LoadBlock() loads an indexed block at a specific height
func (s *StateMachine) LoadBlock(height uint64) (*lib.BlockResult, lib.ErrorI) {
	// ensure the 'load height' is not genesis
	if height <= 1 {
		height = 1
	}
	// ensure the store is the proper type to allow indexer actions
	store, ok := s.store.(lib.RIndexerI)
	if !ok {
		return nil, ErrWrongStoreType()
	}
	// get the block result from the indexer at the 'load height'
	return store.GetBlockByHeight(height)
}

// LoadBlock() loads an indexed block at a specific height
func (s *StateMachine) LoadBlockAndCertificate(height uint64) (cert *lib.QuorumCertificate, block *lib.BlockResult, err lib.ErrorI) {
	// ensure the 'load height' is not genesis
	if height <= 1 {
		height = 1
	}
	// ensure the store is the proper type to allow indexer actions
	store, ok := s.store.(lib.RIndexerI)
	if !ok {
		return nil, nil, ErrWrongStoreType()
	}
	// get the block result at a specific height
	block, err = store.GetBlockByHeight(height)
	if err != nil {
		return nil, nil, err
	}
	// load the quorum certificate from the indexer
	cert, err = s.LoadCertificateHashesOnly(height)
	// exit
	return
}

// GetMaxValidators() returns the max validators per committee
func (s *StateMachine) GetMaxValidators() (uint64, lib.ErrorI) {
	// get the parameters for the validator space from state
	valParams, err := s.GetParamsVal()
	if err != nil {
		return 0, err
	}
	// return the max committee size
	return valParams.MaxCommitteeSize, nil
}

// GetMaxBlockSize() returns the maximum size of a block
func (s *StateMachine) GetMaxBlockSize(lastQC ...*lib.QuorumCertificate) (uint64, lib.ErrorI) {
	// get the parameters for the consensus space from state
	consParams, err := s.GetParamsCons()
	if err != nil {
		return 0, err
	}
	version, err := consParams.ParseProtocolVersion()
	if err != nil {
		return 0, err
	}
	reserve := uint64(lib.LegacyMaxBlockHeaderSize)
	quantum := version.enabledAt(QuantumOperatorVersion, s.Height())
	if quantum {
		reserve = lib.MaxBlockHeaderSize
	}
	if consParams.BlockSize < reserve {
		return 0, ErrInvalidParam(ParamBlockSize)
	}
	if quantum && len(lastQC) > 0 {
		reserve = max(reserve, lib.BlockHeaderSizeWithQC(lastQC[0]))
	}
	// A large preceding certificate can consume the entire transaction budget.
	return consParams.BlockSize - min(consParams.BlockSize, reserve), nil
}

// LoadRootChainInfo() returns the 'need-to-know' information for a nested chain
func (s *StateMachine) LoadRootChainInfo(id, height uint64) (*lib.RootChainInfo, lib.ErrorI) {
	defer lib.TimeTrack(s.log, time.Now(), 750*time.Millisecond)
	lastHeight := uint64(1)
	// update the metrics once complete
	defer s.Metrics.UpdateGetRootChainInfo(time.Now())
	// if height is 0; use the latest height
	if height == 0 {
		height = s.height
	}
	// ensure lastHeight is not < 0
	if height != 1 {
		lastHeight = height - 1
	}
	// get the latest state machine
	sm, err := s.TimeMachine(height)
	if err != nil {
		return nil, err
	}
	defer sm.Discard()
	// get the previous state machine height
	lastSM, err := s.TimeMachine(lastHeight)
	if err != nil {
		return nil, err
	}
	defer lastSM.Discard()
	// get the committee
	validatorSet, err := sm.GetCommitteeMembers(id)
	if err != nil {
		return nil, err
	}
	// get the n-1 committee
	lvs, err := lastSM.GetCommitteeMembers(id)
	if err != nil {
		return nil, err
	}
	// get the delegate lottery winner
	lotteryWinner, err := sm.LotteryWinner(id)
	if err != nil {
		return nil, err
	}
	// get the order book
	orders, err := sm.GetOrderBook(id)
	if err != nil {
		return nil, err
	}
	// return the root chain info
	return &lib.RootChainInfo{
		RootChainId:      s.Config.ChainId,
		Height:           sm.height,
		ValidatorSet:     validatorSet.ValidatorSet,
		LastValidatorSet: lvs.ValidatorSet,
		LotteryWinner:    lotteryWinner,
		Orders:           orders,
	}, nil
}

// Copy() makes a clone of the state machine
// this feature is used in mempool operation to be able to maintain a parallel ephemeral state without affecting the underlying state machine
func (s *StateMachine) Copy() (*StateMachine, lib.ErrorI) {
	// ensure the store is the right type to 'clone' itself
	st, ok := s.store.(lib.StoreI)
	if !ok {
		return nil, ErrWrongStoreType()
	}
	// make a clone of the store
	storeCopy, err := st.Copy()
	if err != nil {
		return nil, err
	}
	// return the clone state machine object reference
	return &StateMachine{
		store:              storeCopy,
		ProtocolVersion:    s.ProtocolVersion,
		NetworkID:          s.NetworkID,
		height:             s.height,
		totalVDFIterations: s.totalVDFIterations,
		slashTracker:       NewSlashTracker(),
		proposeVoteConfig:  s.proposeVoteConfig,
		events:             new(lib.EventsTracker),
		Config:             s.Config,
		Plugin:             s.Plugin,
		log:                s.log,
		cache: &cache{
			accounts:     make(map[uint64]*Account),
			pools:        make(map[uint64]*Pool),
			rootDexBatch: s.cache.rootDexBatch,
			sharedCache:  s.cache.sharedCache,
		},
		LastValidatorSet: s.LastValidatorSet,
	}, nil
}

// Set() upserts a key-value pair under a key
func (s *StateMachine) Set(k, v []byte) (err lib.ErrorI) { return s.Store().Set(k, v) }

// Get() retrieves a key-value pair under a key
// NOTE: returns (nil, nil) if no value is found for that key
func (s *StateMachine) Get(key []byte) (bz []byte, err lib.ErrorI) { return s.Store().Get(key) }

// Delete() deletes a key-value pair under a key
func (s *StateMachine) Delete(key []byte) lib.ErrorI { return s.Store().Delete(key) }

// Iterator() creates and returns an iterator for the state machine's underlying store
// starting at the specified key and iterating lexicographically
func (s *StateMachine) Iterator(key []byte) (lib.IteratorI, lib.ErrorI) {
	return s.Store().Iterator(key)
}

// IteratorAndAppend() aggregates an array of raw bytes from an iterator
func (s *StateMachine) IterateAndAppend(prefix []byte) (result [][]byte, err lib.ErrorI) {
	// iterate through the account prefix
	it, err := s.Iterator(prefix)
	if err != nil {
		return nil, err
	}
	defer it.Close()
	// for each item of the iterator
	for ; it.Valid(); it.Next() {
		result = append(result, it.Value())
	}
	// return the result
	return result, nil
}

// RevIterator() creates and returns an iterator for the state machine's underlying store
// starting at the end-prefix of the specified key and iterating reverse lexicographically
func (s *StateMachine) RevIterator(key []byte) (lib.IteratorI, lib.ErrorI) {
	return s.Store().RevIterator(key)
}

// DeleteAll() deletes all key-value pairs under a set of keys
func (s *StateMachine) DeleteAll(keys [][]byte) (err lib.ErrorI) {
	// for each key in the key list
	for _, key := range keys {
		// delete the key
		if err = s.Delete(key); err != nil {
			// if err then exit
			return
		}
	}
	// exit
	return
}

// IterateAndExecute() creates an iterator and executes a callback function for each key-value pair
func (s *StateMachine) IterateAndExecute(prefix []byte, callback func(key, value []byte) lib.ErrorI) (err lib.ErrorI) {
	// create an iterator for the prefix
	it, err := s.Iterator(prefix)
	if err != nil {
		return err
	}
	// ensure it's cleaned up
	defer it.Close()
	// for each value in the iterator
	for ; it.Valid(); it.Next() {
		// execute the callback
		if err = callback(it.Key(), it.Value()); err != nil {
			// if err then exit
			return
		}
	}
	// exit
	return
}

// TxnWrap() is an atomicity and consistency feature that enables easy rollback of changes by discarding the transaction if an error occurs
func (s *StateMachine) TxnWrap() (lib.StoreI, lib.ErrorI) {
	// ensure the store may be 'cache wrapped' in a 'database transaction'
	store, ok := s.store.(lib.StoreI)
	if !ok {
		return nil, ErrWrongStoreType()
	}
	// create a new 'database transaction'
	txn := store.NewTxn()
	// set the store as that transaction
	s.SetStore(txn)
	// return the transaction to be cleaned up by the caller
	return txn, nil
}

// SetRooDexCache sets the root dex batch cache for the state machine
func (s *StateMachine) SetRootDexCache(batch *lib.DexBatch) { s.cache.rootDexBatch = batch }

// Reset() resets the state store and the slash tracker
func (s *StateMachine) Reset() {
	// reset the slash tracker
	s.slashTracker = NewSlashTracker()
	// reset caches
	s.ResetCaches()
	// reset the state store
	s.store.(lib.StoreI).Reset()
}

// ResetCaches() dumps the state machine caches
func (s *StateMachine) ResetCaches() {
	s.cache.accounts = make(map[uint64]*Account)
	s.cache.pools = make(map[uint64]*Pool)
	s.cache.liveValidators = nil
	s.cache.sharedValidatorSet = 0
	// Params caches must not outlive the current store view, otherwise Reset()/rollback
	// can leave the FSM reading stale values that disagree with the underlying store.
	s.cache.valParams = nil
	s.cache.feeParams = nil
	s.cache.rootDexBatch = nil
}

// nonEmptyHash() ensures the hash isn't empty
// substituting a dummy hash in its place
func nonEmptyHash(h []byte) []byte {
	if len(h) == 0 {
		h = []byte(strings.Repeat("F", crypto.HashSize))
	}
	return h
}

// various self-explanatory 1 line functions below
func (s *StateMachine) Store() lib.RWStoreI                           { return s.store }
func (s *StateMachine) SetStore(store lib.RWStoreI)                   { s.store = store }
func (s *StateMachine) Height() uint64                                { return s.height }
func (s *StateMachine) TotalVDFIterations() uint64                    { return s.totalVDFIterations }
func (s *StateMachine) Discard()                                      { s.store.(lib.StoreI).Discard() }
func (s *StateMachine) ProposalVoteConfig() GovProposalVoteConfig     { return s.proposeVoteConfig }
func (s *StateMachine) SetProposalVoteConfig(c GovProposalVoteConfig) { s.proposeVoteConfig = c }

// isRestricted() checks if an address is restricted from transacting
func (s *StateMachine) isRestricted(address []byte) bool {
	if len(address) != crypto.AddressSize {
		return false
	}
	value := hex.EncodeToString(address)
	if _, found := lib.RestrictedAddresses[value]; found {
		return true
	}
	// AcceptAllProposals bypasses only node-local restrictions that may vary across validators and affect BFT consensus; the deterministic hardcoded list always applies.
	if s.proposeVoteConfig == AcceptAllProposals {
		return false
	}
	for _, configured := range s.Config.RestrictedAddresses {
		if strings.TrimPrefix(strings.ToLower(configured), "0x") == value {
			return true
		}
	}
	return false
}

var _ lib.PluginCompatibleFSM = new(StateMachine)

// StateRead() implements the 'state read' interface for plugins
func (s *StateMachine) StateRead(request *lib.PluginStateReadRequest) (response lib.PluginStateReadResponse, err lib.ErrorI) {
	// for each 'get' request
	for _, getRequest := range request.Keys {
		var value []byte
		// execute the 'get'
		value, err = s.Get(getRequest.Key)
		if err != nil {
			return
		}
		// build the base result
		result := &lib.PluginReadResult{
			QueryId: getRequest.QueryId,
			Entries: []*lib.PluginStateEntry{{Key: getRequest.Key, Value: value}},
		}
		// if a proof was requested, attach the merkle membership/non-membership proof for the key.
		// NOTE: this is only meaningful on the detached, read-only query path (a committed snapshot,
		// whose store implements ProveStoreI). Lifecycle reads never set prove, so the live store is
		// untouched here.
		if getRequest.Prove {
			prover, ok := s.Store().(lib.ProveStoreI)
			if !ok {
				err = ErrWrongStoreType()
				return
			}
			var proof []*lib.Node
			if proof, err = prover.GetProof(getRequest.Key); err != nil {
				return
			}
			result.Proof = pluginProofNodes(proof)
			// a non-empty value means the key exists (membership); empty means absence
			result.Exists = len(value) != 0
		}
		// add to the response
		response.Results = append(response.Results, result)
	}
	// for each 'iteration' request
	for _, r := range request.Ranges {
		var it lib.IteratorI
		// execute the 'iteration'
		if r.Reverse {
			it, err = s.RevIterator(r.Prefix)
		} else {
			it, err = s.Iterator(r.Prefix)
		}
		// handle error
		if err != nil {
			return
		}
		// calculate entries
		var entries []*lib.PluginStateEntry
		// apply the default range limit
		if r.Limit == 0 {
			r.Limit = defaultPluginStateReadLimit
		}
		// while the iterator is valid and the limit is not reached
		for i := uint64(0); i < r.Limit && it.Valid(); i++ {
			entries = append(entries, &lib.PluginStateEntry{
				Key:   it.Key(),
				Value: it.Value(),
			})
			it.Next()
		}
		it.Close()
		// add to the response
		response.Results = append(response.Results, &lib.PluginReadResult{
			QueryId: r.QueryId,
			Entries: entries,
		})
	}
	return
}

// pluginProofNodes() converts internal sparse-merkle-tree proof nodes into the plugin wire shape
// (key, value, bitmask) consumed by light clients to reconstruct the root and verify the proof.
func pluginProofNodes(proof []*lib.Node) []*lib.ProofNode {
	out := make([]*lib.ProofNode, len(proof))
	for i, n := range proof {
		out[i] = &lib.ProofNode{Key: n.Key, Value: n.Value, Bitmask: n.Bitmask}
	}
	return out
}

// StateWrite() implements the 'state write' interface for plugins
func (s *StateMachine) StateWrite(request *lib.PluginStateWriteRequest) (response lib.PluginStateWriteResponse, err lib.ErrorI) {
	// GUARD: validate the ENTIRE batch BEFORE applying any operation, so a misconfigured plugin can
	// never (even partially) persist records that collide with reserved core state prefixes. This
	// panics loudly rather than silently corrupting consensus state (e.g. writing a custom record
	// under the validators prefix, which would later be mis-decoded as a Validator).
	for _, setRequest := range request.Sets {
		assertPluginKeyWritable(setRequest.Key)
	}
	for _, delRequest := range request.Deletes {
		assertPluginKeyWritable(delRequest.Key)
	}
	// Plugin writes bypass typed setters, so cached accounts and pools may be stale.
	s.cache.accounts = make(map[uint64]*Account)
	s.cache.pools = make(map[uint64]*Pool)
	// for each 'set' request
	for _, setRequest := range request.Sets {
		// execute the 'set'
		if err = s.Set(setRequest.Key, setRequest.Value); err != nil {
			return
		}
	}
	// for each 'del' request
	for _, delRequest := range request.Deletes {
		// execute the 'delete'
		if err = s.Delete(delRequest.Key); err != nil {
			return
		}
	}
	return
}

// pluginWritableCorePrefixes are the only core-owned store prefixes a plugin is permitted to write.
// Plugins share the FSM keyspace, so they may interoperate with accounts and pools (e.g. a custom
// 'send' that moves real balances), but writing under any OTHER core prefix would corrupt consensus
// state and collide with plugin records on range reads.
var pluginWritableCorePrefixes = map[byte]struct{}{
	accountPrefix[0]: {},
	poolPrefix[0]:    {},
}

// corePrefixNames maps every reserved single-byte core store prefix to a human-readable name.
var corePrefixNames = map[byte]string{
	accountPrefix[0]:          "accounts",
	poolPrefix[0]:             "pools",
	validatorPrefix[0]:        "validators",
	committeePrefix[0]:        "committees",
	unstakePrefix[0]:          "unstaking",
	pausedPrefix[0]:           "paused",
	paramsPrefix[0]:           "params",
	nonSignerPrefix[0]:        "non-signers",
	lastProposersPrefix[0]:    "last-proposers",
	supplyPrefix[0]:           "supply",
	delegatePrefix[0]:         "delegations",
	committeesDataPrefix[0]:   "committees-data",
	orderBookPrefix[0]:        "order-book",
	retiredCommitteePrefix[0]: "retired-committees",
	dexPrefix[0]:              "dex",
}

// assertPluginKeyWritable panics if a plugin write targets a reserved core prefix it must not touch.
// Plugins choose their own key prefixes in plugin code (nothing is declared to core up front), so a
// state write is the earliest point at which core can deterministically detect a colliding prefix.
// Panicking here guarantees a misconfigured plugin can NEVER silently persist records that collide
// with core state (the bug class where, e.g., custom records written under prefix 3 are later read
// back as core validators). Plugin-owned records must use prefixes OUTSIDE the core-reserved range.
func assertPluginKeyWritable(key []byte) {
	// decode the leading length-prefixed segment; core store prefixes are a single byte
	segments, err := decodeLengthPrefixedSafe(key)
	if err != nil || len(segments) == 0 || len(segments[0]) != 1 {
		// not a recognizable single-byte-prefixed core key; nothing to enforce
		return
	}
	prefix := segments[0][0]
	// only reserved core prefixes are enforced; plugin-owned prefixes (outside 1-15) are always fine
	name, isCore := corePrefixNames[prefix]
	if !isCore {
		return
	}
	// accounts/pools are explicitly shared with plugins for interoperability
	if _, allowed := pluginWritableCorePrefixes[prefix]; allowed {
		return
	}
	panic(fmt.Sprintf(
		"plugin attempted to write to reserved core state prefix %d (%s); plugins share the FSM "+
			"keyspace and may only write to accounts/pools or use key prefixes OUTSIDE the "+
			"core-reserved range (1-15) for their own records — see plugin TUTORIAL.md "+
			"'avoid prefix collisions'", prefix, name,
	))
}
