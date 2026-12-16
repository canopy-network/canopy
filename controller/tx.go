package controller

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/canopy-network/canopy/bft"

	"github.com/canopy-network/canopy/fsm"
	"github.com/canopy-network/canopy/lib"
	"github.com/canopy-network/canopy/lib/crypto"
	"github.com/canopy-network/canopy/p2p"
	ethTypes "github.com/ethereum/go-ethereum/core/types"
	lru "github.com/hashicorp/golang-lru/v2"
)

/* This file implements logic for transaction sending and handling as well as memory pooling */

const slowProposalBuildThreshold = 2 * time.Second

// SendTxMsgs() routes generated transaction messages to the listener for processing + gossiping
func (c *Controller) SendTxMsgs(txs [][]byte) lib.ErrorI {
	// create a transaction message object using the tx bytes and the chain id
	msg := &lib.TxMessage{ChainId: c.Config.ChainId, Txs: txs}
	// send the transaction message to the listener using internal routing
	return c.P2P.SelfSend(c.PublicKey, Tx, msg)
}

// ListenForTx() listen for inbound tx messages, internally route them, and gossip them to peers
func (c *Controller) ListenForTx() {
	// create a new message cache to filter out duplicate transaction messages
	cache := lib.NewMessageCache()
	// wait and execute for each inbound transaction message
	for msg := range c.P2P.Inbox(Tx) {
		// if the chain is syncing, just return without handling
		if c.isSyncing.Load() {
			// exit
			continue
		}
		func() {
			// check and add the message to the cache to prevent duplicates
			if ok := cache.Add(msg); !ok {
				// if duplicate, exit
				return
			}
			c.log.Debug("Handling transaction")
			// create a convenience variable for the identity of the sender
			senderID := msg.Sender.Address.PublicKey
			// try to unmarshal the p2p message as a tx message
			txMsg := new(lib.TxMessage)
			if err := lib.Unmarshal(msg.Message, txMsg); err != nil {
				// log the unexpected behavior
				c.log.Warnf("Non-Tx message from %s", lib.BytesToTruncatedString(senderID))
				// slash the peer's reputation score
				c.P2P.ChangeReputation(senderID, p2p.InvalidMsgRep)
				// exit
				return
			}
			// if the message is empty
			if txMsg.String() == "" {
				// log the unexpected behavior
				c.log.Warnf("Empty tx message from %s", lib.BytesToTruncatedString(senderID))
				// slash the peers reputation score
				c.P2P.ChangeReputation(senderID, p2p.InvalidMsgRep)
				// exit
				return
			}
			// route the transactions to the mempool handler
			if err := c.Mempool.HandleTransactions(txMsg.Txs...); err != nil {
				// else - warn of the error
				c.log.Warnf("Handle tx from %s failed with err: %s", lib.BytesToTruncatedString(senderID), err.Error())
				// slash the peers reputation score
				c.P2P.ChangeReputation(senderID, p2p.InvalidTxRep)
				// exit
				return
			}
			// onto the next message
		}()
	}
}

// GetProposalBlockFromMempool() returns the cached proposal block if one has been built
func (c *Controller) GetProposalBlockFromMempool() (p *CachedProposal, ok bool) {
	if cached := c.Mempool.cachedProposal.Load(); cached != nil {
		p, ok = cached.(*CachedProposal)
	}
	return
}

// CheckMempool() periodically checks the mempool:
// - Validates all transactions in the mempool
// - Caches a proposal block based on the current state and the mempool transactions
// - P2P Gossip out any transactions that weren't previously gossiped
func (c *Controller) CheckMempool() {
	deDupe, _ := lru.New[string, struct{}](100_000)
	// if configured to not check mempool besides right after CommitBlock
	if c.Config.LazyMempoolCheckFrequencyS == 0 {
		return
	}
	checkTimer := time.Duration(c.Config.LazyMempoolCheckFrequencyS) * time.Second
	for {
		// skip mempool checks while syncing
		if c.isSyncing.Load() {
			time.Sleep(checkTimer)
			continue
		}
		// keep a list of transaction needing to be gossipped
		var toGossip [][]byte
		// execute in a function call to allow defer
		func() {
			c.Mempool.L.Lock()
			defer c.Mempool.L.Unlock()
			// get the proposal block
			p, ok := c.GetProposalBlockFromMempool()
			// check for stale proposal
			stale := !ok || p.dirtyVersion != c.Mempool.dirtyVersion.Load() || p.proposalVoteConfig != c.currentProposalVoteConfig()
			// if the cached proposal is current or rebuilding is deferred during propose vote
			if !stale || c.Consensus != nil && c.Consensus.CurrentPhase() == lib.Phase_PROPOSE_VOTE {
				return
			}
			// be mempool strict on proposals
			resetProposalConfig := c.SetFSMInConsensusModeForProposals()
			// once done proposing, 'reset' the proposal mode back to default to 'accept all'
			defer func() { resetProposalConfig() }()
			// reset the mempool
			c.Mempool.FSM.Reset()
			// check the mempool to cache a proposal block and validate the mempool itself
			err := c.Mempool.CheckMempool()
			// exit on error
			if err != nil {
				return
			}
			// get the transactions to gossip
			toGossip = c.Mempool.GetTransactions(math.MaxUint64)
		}()
		// for each transaction to gossip
		var dedupedTxs [][]byte
		for _, tx := range toGossip {
			// get the key for the transaction
			key := crypto.HashString(tx)
			// if not already gossiped
			if _, found := deDupe.Get(key); !found {
				// add to the de-dupe list
				deDupe.Add(key, struct{}{})
				dedupedTxs = append(dedupedTxs, tx)
			}
		}
		if len(dedupedTxs) != 0 {
			// gossip the transactions to peers
			if err := c.P2P.SendToPeers(Tx, &lib.TxMessage{ChainId: c.Config.ChainId, Txs: dedupedTxs}); err != nil {
				// log the gossip error
				c.log.Error(fmt.Sprintf("unable to gossip tx with err: %s", err.Error()))
			}
		}
		// sleep until the next periodic check
		time.Sleep(checkTimer)
	}
}

// Mempool accepts or rejects incoming txs based on the mempool (ephemeral copy) state
// - invalidate cached proposal when
//   - mempool dropped some percent of the lowest fee txs
//   - new tx has higher fee than the lowest
//
// - notes:
//   - new tx added may also be evicted, this is expected behavior
type Mempool struct {
	controller      *Controller
	lib.Mempool                        // the memory pool itself defined as an interface
	L               *sync.Mutex        // thread safety at the mempool level
	FSM             *fsm.StateMachine  // the ephemeral finite state machine used to validate inbound transactions
	cachedResults   lib.TxResults      // a memory cache of transaction results for the json rpc
	cachedFailedTxs *lib.FailedTxCache // a memory cache of failed transactions for tracking
	metrics         *lib.Metrics       // telemetry
	address         crypto.AddressI    // validator identity
	cachedProposal  atomic.Value       // the cached block proposal set when mempool is 'checked'
	dirtyVersion    atomic.Uint64      // a monotonic version tracking proposal inputs that invalidate the cache
	proposalGate    sync.RWMutex       // gives a consensus-critical leader priority over new transaction admission
	cancelL         sync.Mutex         // protects the active proposal-build cancellation function
	stop            context.CancelFunc // the cancellable context of the mempool
	log             lib.LoggerI        // the logger
}

// cancelProposalBuild() safely asks an in-flight speculative mempool build to yield CPU to consensus validation.
func (m *Mempool) cancelProposalBuild() {
	m.cancelL.Lock()
	defer m.cancelL.Unlock()
	if m.stop != nil {
		m.stop()
	}
}

// setProposalBuildCancel() publishes the cancellation function for the active speculative proposal build.
func (m *Mempool) setProposalBuildCancel(stop context.CancelFunc) {
	m.cancelL.Lock()
	m.stop = stop
	m.cancelL.Unlock()
}

type CachedProposal struct {
	Block              *lib.Block
	BlockResult        *lib.BlockResult
	CertResults        *lib.CertificateResult
	rcBuildHeight      uint64
	dirtyVersion       uint64
	proposalVoteConfig fsm.GovProposalVoteConfig
}

// NewMempool() creates a new instance of a Mempool structure
func NewMempool(fsm *fsm.StateMachine, address crypto.AddressI, config lib.MempoolConfig, metrics *lib.Metrics, log lib.LoggerI) (m *Mempool, err lib.ErrorI) {
	// initialize the structure
	m = &Mempool{
		Mempool:         lib.NewMempool(config),
		L:               &sync.Mutex{},
		cachedProposal:  atomic.Value{},
		cachedFailedTxs: lib.NewFailedTxCache(),
		metrics:         metrics,
		address:         address,
		log:             log,
	}
	// make an 'mempool (ephemeral copy) state' so the mempool can maintain only 'valid' transactions despite dependencies and conflicts
	m.FSM, err = fsm.Copy()
	// if an error occurred copying the fsm
	if err != nil {
		return nil, err
	}
	// exit
	return m, err
}

// HandleTransactions() attempts to add transactions to the mempool, allowing normal fee-based eviction.
func (m *Mempool) HandleTransactions(tx ...[]byte) (err lib.ErrorI) {
	return m.handleTransactions(false, nil, tx...)
}

// HandleTransactionAndVerifyRetained() adds one transaction and reports if fee-based eviction removed it.
// This is used by synchronous submission APIs and must not be used to classify peer transactions as invalid.
func (m *Mempool) HandleTransactionAndVerifyRetained(tx, replace []byte) lib.ErrorI {
	return m.handleTransactions(true, replace, tx)
}

func (m *Mempool) handleTransactions(verifyRetained bool, replace []byte, tx ...[]byte) (err lib.ErrorI) {
	m.proposalGate.RLock()
	defer m.proposalGate.RUnlock()
	m.L.Lock()
	defer m.L.Unlock()
	// add a transaction to the mempool
	recheck, err := m.AddTransactions(tx...)
	if err != nil {
		// exit with the error
		return
	}
	// invalidate the cached proposal version when the mempool changed
	if recheck {
		m.dirtyVersion.Add(1)
	}
	if verifyRetained && !m.Contains(crypto.HashString(tx[0])) {
		return lib.NewError(lib.CodeInvalidArgument, lib.ConsensusModule, "transaction evicted from mempool")
	}
	if len(replace) != 0 {
		m.DeleteTransaction(replace)
	}
	// exit
	return
}

// CheckMempool() Checks each transaction in the mempool and caches a block proposal
func (m *Mempool) CheckMempool() (err lib.ErrorI) {
	startTime := time.Now()
	m.log.Info("Validating mempool and caching a new proposal block")
	var lastQC *lib.QuorumCertificate
	if m.FSM.Height() > 1 {
		lastQC, err = m.FSM.LoadCertificateHashesOnly(m.FSM.Height() - 1)
		if err != nil {
			return err
		}
	}
	maxBlockSize, err := m.FSM.GetMaxBlockSize(lastQC)
	if err != nil {
		return err
	}
	// setup a context with cancel
	ctx, stop := context.WithCancel(context.Background())
	// set the cancel function
	m.setProposalBuildCancel(stop)
	defer stop()
	// calculate rc build height
	ownRoot, err := m.FSM.LoadIsOwnRoot()
	if err != nil {
		m.log.Error(err.Error())
	}
	rcBuildHeight := uint64(0)
	var rootDexBatch *lib.DexBatch
	// if ownRoot
	if ownRoot {
		rcBuildHeight = m.FSM.Height()
	} else {
		// Use mempool FSM snapshot to avoid races with controller FSM resets.
		var rootChainID uint64
		var e lib.ErrorI
		if rootChainID, e = m.FSM.GetRootChainId(); e != nil {
			m.log.Error(e.Error())
		} else {
			rcBuildHeight = m.controller.RCManager.GetHeight(rootChainID)
		}
		// for nested chains fetch and cache the DEX root batch, liveness is handled on the certificate results
		rootDexBatch, err = m.controller.RCManager.GetDexBatch(rootChainID,
			rcBuildHeight, m.controller.Config.ChainId, false)
		if err != nil {
			// CRITICAL: if the root chain query fails (e.g. the root-chain RPC/websocket is
			// momentarily unreachable and returns EOF), DO NOT proceed to build a proposal.
			// Caching a proposal with a nil root dex batch produces a state root that diverges
			// from the deterministic value other nodes (and this node at commit time, which uses
			// the embedded qc.Results.RootDexBatch) compute. That divergence surfaces as
			// 'unequal block hash' and wedges consensus until the connection recovers.
			// Bail out instead and keep the last valid cached proposal; the next check (or the
			// next CommitCertificate) rebuilds it once the root chain is reachable again.
			m.log.Warnf("Check Mempool skipped: unable to fetch root dex batch: %s", err.Error())
			return
		}
	}
	var (
		block              *lib.Block
		blockResult        *lib.BlockResult
		result             *lib.ApplyBlockResults
		buildVersion       uint64
		applyBlockDuration time.Duration
	)
	for {
		buildVersion = m.dirtyVersion.Load()
		block = &lib.Block{
			BlockHeader:  &lib.BlockHeader{LastQuorumCertificate: lastQC, Time: uint64(time.Now().UnixMicro()), ProposerAddress: m.address.Bytes()},
			Transactions: m.GetTransactions(maxBlockSize),
		}
		if rootDexBatch != nil {
			m.FSM.SetRootDexCache(rootDexBatch)
		}
		// Apply one block-sized prefix, evict failures, reset speculative state, and refill before caching.
		applyBlockStartTime := time.Now()
		block.BlockHeader, result, err = m.FSM.ApplyBlock(ctx, block, true)
		applyDuration := time.Since(applyBlockStartTime)
		applyBlockDuration += applyDuration
		if m.metrics != nil {
			m.metrics.ProposalApplyBlockTime.Observe(applyDuration.Seconds())
		}
		if err != nil {
			m.log.Warnf("Check Mempool error: %s", err.Error())
			if m.dirtyVersion.Load() == buildVersion {
				m.dirtyVersion.Add(1)
			}
			return err
		}
		if len(result.Failed) == 0 {
			break
		}
		failedTxBz := make([][]byte, 0, len(result.Failed))
		for _, failed := range result.Failed {
			m.cachedFailedTxs.Add(failed)
			failedTxBz = append(failedTxBz, failed.GetBytes())
			m.log.Warnf("%s", failed.Error)
		}
		m.DeleteTransaction(failedTxBz...)
		m.dirtyVersion.Add(1)
		m.log.Warnf("Removed failed %d txs from mempool; refilling proposal", len(result.Failed))
		m.FSM.Reset()
	}
	// set the block result block header
	blockResult = &lib.BlockResult{BlockHeader: block.BlockHeader, Transactions: result.Results, Events: result.Events}
	// cache the proposal
	certResultsStartTime := time.Now()
	certResults := m.controller.NewCertificateResults(m.FSM, block, blockResult, &bft.ByzantineEvidence{DSE: bft.DoubleSignEvidences{}}, rcBuildHeight)
	certResultsDuration := time.Since(certResultsStartTime)
	if m.metrics != nil {
		m.metrics.ProposalCertResultsTime.Observe(certResultsDuration.Seconds())
	}
	m.cachedProposal.Store(&CachedProposal{
		Block:              block,
		BlockResult:        blockResult,
		CertResults:        certResults,
		rcBuildHeight:      rcBuildHeight,
		dirtyVersion:       buildVersion,
		proposalVoteConfig: m.FSM.ProposalVoteConfig(),
	})
	// reset the RPC cached results
	m.cachedResults = nil
	// add results to cache
	for _, tx := range blockResult.Transactions {
		// cache the results
		m.cachedResults = append(m.cachedResults, tx)
	}
	// add results to cache
	for _, o := range result.Oversized {
		// cache the results
		o.Index = uint64(len(m.cachedResults))
		m.cachedResults = append(m.cachedResults, o)
	}
	m.log.Info("Done checking mempool")
	totalDuration := time.Since(startTime)
	if m.metrics != nil {
		m.metrics.ProposalBuildTime.Observe(totalDuration.Seconds())
	}
	if totalDuration >= slowProposalBuildThreshold {
		m.log.Warnf("Slow mempool proposal build height=%d txs=%d apply_block=%s cert_results=%s total=%s",
			block.BlockHeader.Height, len(block.Transactions), applyBlockDuration, certResultsDuration, totalDuration)
	}
	// update the mempool metrics
	m.metrics.UpdateMempoolMetrics(m.Mempool.TxCount(), m.Mempool.TxsBytes())
	return nil
}

// GetPendingPage() returns a page of unconfirmed mempool transactions
func (c *Controller) GetPendingPage(p lib.PageParams) (page *lib.Page, err lib.ErrorI) {
	// try to acquire the mempool lock without blocking - if block processing holds it, return empty
	// rather than queuing (100+/sec callers queueing cause TCP write timeouts)
	if c == nil || c.Mempool == nil || c.Mempool.L == nil || !c.Mempool.L.TryLock() {
		return lib.NewPage(p, lib.PendingResultsPageName), nil
	}
	defer c.Mempool.L.Unlock()
	// create a new page and transaction results list to populate
	page, txResults := lib.NewPage(p, lib.PendingResultsPageName), make(lib.TxResults, 0)
	// define a callback to execute when loading the page
	callback := func(item any) (e lib.ErrorI) {
		// cast the item to a transaction result pointer
		v, ok := item.(*lib.TxResult)
		// if the cast failed
		if !ok {
			// exit with error
			return lib.ErrInvalidMessageCast()
		}
		// add to the list
		txResults = append(txResults, v)
		// exit callback
		return
	}
	// populate the page using the 'cached results'
	err = page.LoadArray(c.Mempool.cachedResults, &txResults, callback)
	// exit
	return
}

// GetPendingTxByHash() returns an unconfirmed mempool transaction by hash.
func (c *Controller) GetPendingTxByHash(hash string) (*lib.TxResult, bool) {
	// try to acquire the mempool lock without blocking - return not-found if block processing holds it
	if c == nil || c.Mempool == nil || c.Mempool.L == nil || !c.Mempool.L.TryLock() {
		return nil, false
	}
	defer c.Mempool.L.Unlock()
	normalizedHash := normalizeTxHash(hash)
	for _, tx := range c.Mempool.cachedResults {
		if tx == nil {
			continue
		}
		if normalizeTxHash(tx.TxHash) == normalizedHash {
			return tx, true
		}
		if tx.Transaction != nil && fsm.IsRLPMemo(tx.Transaction.Memo) && tx.Transaction.Signature != nil {
			var ethTx ethTypes.Transaction
			if ethTx.UnmarshalBinary(tx.Transaction.Signature.Signature) == nil && normalizeTxHash(ethTx.Hash().Hex()) == normalizedHash {
				return tx, true
			}
		}
	}
	return nil, false
}

// IsFailedTx reports whether stateful mempool validation rejected a transaction.
func (c *Controller) IsFailedTx(hash string) bool {
	if c == nil || c.Mempool == nil || c.Mempool.cachedFailedTxs == nil {
		return false
	}
	_, found := c.Mempool.cachedFailedTxs.Get(normalizeTxHash(hash))
	return found
}

// GetPendingNonce recommends the next nonce after the latest validated mempool snapshot.
func (c *Controller) GetPendingNonce(address crypto.AddressI, confirmed uint64) uint64 {
	if c == nil || c.Mempool == nil || c.Mempool.L == nil || !c.Mempool.L.TryLock() {
		return confirmed
	}
	defer c.Mempool.L.Unlock()
	for _, result := range c.Mempool.cachedResults {
		if result == nil || result.Transaction == nil || result.Transaction.Memo != fsm.RLPV2Indicator ||
			!bytes.Equal(result.Sender, address.Bytes()) || result.Transaction.Nonce < confirmed || result.Transaction.Nonce == math.MaxUint64 {
			continue
		}
		confirmed = result.Transaction.Nonce + 1
	}
	return confirmed
}

func normalizeTxHash(hash string) string {
	return strings.TrimPrefix(strings.ToLower(hash), "0x")
}

// GetFailedTxsPage() returns a list of failed mempool transactions for the given address, or all cached failed transactions if address is empty
func (c *Controller) GetFailedTxsPage(address string, p lib.PageParams) (page *lib.Page, err lib.ErrorI) {
	// try to acquire the lock without blocking — return empty if block processing holds it
	if !c.TryLock() {
		return lib.NewPage(p, lib.FailedTxsPageName), nil
	}
	defer c.Unlock()
	// create a new page and failed transaction results list to populate
	page, failedTxs := lib.NewPage(p, lib.FailedTxsPageName), make(lib.FailedTxs, 0)
	// define a callback to execute when loading the page
	callback := func(item any) (e lib.ErrorI) {
		// cast the item to a 'failed transaction' object
		v, ok := item.(*lib.FailedTx)
		// if the cast failed
		if !ok {
			// exit with error
			return lib.ErrInvalidMessageCast()
		}
		// add to the failed list
		failedTxs = append(failedTxs, v)
		// exit callback
		return
	}
	// populate the page using the 'failed cache'
	err = page.LoadArray(c.Mempool.cachedFailedTxs.GetFailedForAddress(address), &failedTxs, callback)
	// exit
	return
}
