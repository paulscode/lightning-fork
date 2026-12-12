package lnwallet

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/lnwire"
)

// A splice moves a channel to a new funding output. From the moment the
// splice's commitments are signed until it locks, every commitment exists
// once per funding output: the current one and each pending splice's. They
// share the HTLCs, the fee rate, the commitment number and point; they differ
// in the funding input, the capacity and the two balances, which move by the
// splice's contributions. A pending splice's commitments are rebuilt from the
// current funding's, so the two can't drift apart.

// MaxPendingFundings is how many splices of one channel may be pending at
// once: a batch carries at most lnwire.MaxBatchSize signatures, one of them
// for the current funding.
const MaxPendingFundings = lnwire.MaxBatchSize - 1

var (
	// ErrNotQuiescent is returned when the splice's own commitments are
	// exchanged while either commitment chain has an unacknowledged
	// state or updates are waiting to be signed.
	ErrNotQuiescent = errors.New("channel has updates in flight")

	// ErrUnknownFunding is returned for a funding txid that is neither
	// the channel's nor a pending splice's.
	ErrUnknownFunding = errors.New("unknown funding transaction")

	// ErrSpliceNotExchanged is returned for a commitment step while a
	// pending splice's own commitments haven't been exchanged both ways:
	// the step would move the heights they are signed at.
	ErrSpliceNotExchanged = errors.New("splice commitments not exchanged")
)

// commitFunding is the funding output a commitment spends.
type commitFunding struct {
	// txIn spends the funding output.
	txIn wire.TxIn

	// capacity is the funding output's value.
	capacity btcutil.Amount

	// localDelta and remoteDelta are the changes a pending splice makes
	// to each side's balance, in millisatoshis; zero for the current
	// funding.
	localDelta, remoteDelta int64

	// localKey and remoteKey are a pending splice's funding keys, nil for
	// the current funding's. Each side's anchor locks to its key in the
	// funding output the commitment spends (BOLT 3).
	localKey, remoteKey *btcec.PublicKey
}

// configs returns the channel configurations a commitment on this funding is
// built with: the channel's, with a pending splice's funding keys.
func (f commitFunding) configs(ch *channeldb.OpenChannel) (
	*channeldb.ChannelConfig, *channeldb.ChannelConfig) {

	local, remote := ch.LocalChanCfg, ch.RemoteChanCfg
	if f.localKey != nil {
		local.MultiSigKey.PubKey = f.localKey
	}
	if f.remoteKey != nil {
		remote.MultiSigKey.PubKey = f.remoteKey
	}

	return &local, &remote
}

// applyDeltas moves pre-fee balances by the funding's deltas. A balance that
// would go negative is an error: the splice took more than the side had.
func (f commitFunding) applyDeltas(ours,
	theirs lnwire.MilliSatoshi) (lnwire.MilliSatoshi, lnwire.MilliSatoshi,
	error) {

	apply := func(b lnwire.MilliSatoshi, delta int64,
		who string) (lnwire.MilliSatoshi, error) {

		if b > math.MaxInt64 {
			return 0, fmt.Errorf("%s balance out of range", who)
		}
		v := int64(b) + delta
		if (delta > 0 && v < int64(b)) || v < 0 {
			return 0, fmt.Errorf("%w: %s balance %v moved by %d msat",
				ErrBelowChanReserve, who, b, delta)
		}

		return lnwire.MilliSatoshi(v), nil
	}

	ours, err := apply(ours, f.localDelta, "our")
	if err != nil {
		return 0, 0, err
	}
	theirs, err = apply(theirs, f.remoteDelta, "their")
	if err != nil {
		return 0, 0, err
	}

	return ours, theirs, nil
}

// fundingReserves are the channel reserves, ours and the peer's, a
// commitment on a funding is held to (prototype: per-funding reserves). A
// pending splice's commitments are held to the splice's own reserve, 1% of
// its capacity or the opener's dust limit, from negotiation on; the current
// funding's to the channel's.
func (lc *LightningChannel) fundingReserves(f commitFunding) (btcutil.Amount,
	btcutil.Amount) {

	txid := f.txIn.PreviousOutPoint.Hash
	if txid == (chainhash.Hash{}) ||
		txid == lc.channelState.CurrentFundingOutpoint().Hash {

		return lc.channelState.LocalChanCfg.ChanReserve,
			lc.channelState.RemoteChanCfg.ChanReserve
	}
	r := lc.spliceReserveFor(f.capacity)

	return r, r
}

// currentCommitFunding returns the channel's current funding output.
func (lc *LightningChannel) currentCommitFunding() commitFunding {
	return commitFunding{
		txIn:     fundingTxIn(lc.channelState),
		capacity: lc.channelState.Capacity,
	}
}

// PendingFunding is a splice's funding output, which the channel moves to
// once the splice locks.
type PendingFunding struct {
	// OutPoint is the new funding output.
	OutPoint wire.OutPoint

	// Capacity is its value: the current capacity plus both deltas.
	Capacity btcutil.Amount

	// LocalKey is our key in its 2-of-2 script.
	LocalKey keychain.KeyDescriptor

	// RemoteKey is the peer's key in its 2-of-2 script.
	RemoteKey *btcec.PublicKey

	// LocalDelta and RemoteDelta are the changes to each side's balance:
	// the splice's funding contributions.
	LocalDelta, RemoteDelta btcutil.Amount
}

// pendingFunding is a pending splice with what this channel needs to sign
// and check its commitments.
type pendingFunding struct {
	PendingFunding

	// fundingOutput is the new funding output.
	fundingOutput wire.TxOut

	// signDesc signs for our key in it.
	signDesc *input.SignDescriptor

	// local is our commitment at each height on this funding, with the
	// peer's signatures once received.
	local map[uint64]*commitment

	// remote is the peer's commitment at each height on this funding, as
	// we signed it.
	remote map[uint64]*commitment
}

// retiredFunding is the funding a locked splice replaced, with the peer's
// commitments on it that were unrevoked at the lock: each is logged when the
// peer revokes it, in case a reorg brings the funding back.
type retiredFunding struct {
	txid   chainhash.Hash
	remote map[uint64]*channeldb.ChannelCommitment
}

// txid returns the splice transaction's id.
func (p *pendingFunding) txid() chainhash.Hash {
	return p.OutPoint.Hash
}

// commitFunding returns the funding a commitment on this splice spends.
func (p *pendingFunding) commitFunding() commitFunding {
	return commitFunding{
		txIn:        *wire.NewTxIn(&p.OutPoint, nil, nil),
		capacity:    p.Capacity,
		localDelta:  int64(p.LocalDelta) * 1000,
		remoteDelta: int64(p.RemoteDelta) * 1000,
		localKey:    p.LocalKey.PubKey,
		remoteKey:   p.RemoteKey,
	}
}

// AddPendingFunding adds a splice to the channel's funding set, once its
// transaction is agreed and before its commitments are exchanged. Its
// capacity must be the current one plus both deltas.
func (lc *LightningChannel) AddPendingFunding(f PendingFunding) error {
	lc.Lock()
	defer lc.Unlock()

	switch {
	case lc.spliceRestoreErr != nil:
		return lc.spliceRestoreErr

	// The splice's own commitments are exchanged at the current
	// heights, which must not move until they are.
	case !lc.quiescent():
		return ErrNotQuiescent

	case lc.channelState.ChanType.IsTaproot():
		return errors.New("taproot channels can't be spliced")

	case len(lc.pendingFundings) >= MaxPendingFundings:
		return fmt.Errorf("already %d pending splices",
			len(lc.pendingFundings))

	case f.RemoteKey == nil || f.LocalKey.PubKey == nil:
		return errors.New("pending funding without both keys")

	case f.OutPoint == lc.channelState.CurrentFundingOutpoint():
		return errors.New("pending funding is the current one")

	case f.Capacity != lc.channelState.Capacity+f.LocalDelta+
		f.RemoteDelta:

		return fmt.Errorf("pending funding of %v doesn't match "+
			"capacity %v moved by %v and %v", f.Capacity,
			lc.channelState.Capacity, f.LocalDelta, f.RemoteDelta)
	}
	for _, p := range lc.pendingFundings {
		if p.OutPoint == f.OutPoint {
			return fmt.Errorf("funding %v already pending",
				f.OutPoint)
		}
	}

	// Quiescent, so every update either side sent is in both
	// commitments: nothing taken under earlier splice reserves is left to
	// be sent again, and the leniency for them is over. Ending it here
	// keeps a peer that never sends commitment_signed from stacking the
	// reserves of several splices and draining to the lowest of them.
	lc.clearSpliceLenienceLocked()

	p, err := lc.newPendingFunding(f)
	if err != nil {
		return err
	}
	if err := lc.channelState.EnsureSpliceRecord(p.spliceRecord()); err != nil {
		return err
	}
	lc.pendingFundings = append(lc.pendingFundings, p)

	return nil
}

// newPendingFunding returns a pending splice with its funding script and
// sign descriptor.
func (lc *LightningChannel) newPendingFunding(
	f PendingFunding) (*pendingFunding, error) {

	witnessScript, err := input.GenMultiSigScript(
		f.LocalKey.PubKey.SerializeCompressed(),
		f.RemoteKey.SerializeCompressed(),
	)
	if err != nil {
		return nil, err
	}
	pkScript, err := input.WitnessScriptHash(witnessScript)
	if err != nil {
		return nil, err
	}

	p := &pendingFunding{
		PendingFunding: f,
		fundingOutput: wire.TxOut{
			PkScript: pkScript, Value: int64(f.Capacity),
		},
		local:  make(map[uint64]*commitment),
		remote: make(map[uint64]*commitment),
	}
	p.signDesc = &input.SignDescriptor{
		KeyDesc:       f.LocalKey,
		WitnessScript: witnessScript,
		Output:        &p.fundingOutput,
		HashType:      CommitSigHashType(lc.channelState.ChanType),
		InputIndex:    0,
	}

	return p, nil
}

// PendingFundings returns the channel's pending splices.
func (lc *LightningChannel) PendingFundings() []PendingFunding {
	lc.RLock()
	defer lc.RUnlock()

	fs := make([]PendingFunding, len(lc.pendingFundings))
	for i, p := range lc.pendingFundings {
		fs[i] = p.PendingFunding
	}

	return fs
}

// pendingFunding returns the pending splice with the given txid.
func (lc *LightningChannel) pendingFunding(
	txid chainhash.Hash) (*pendingFunding, error) {

	for _, p := range lc.pendingFundings {
		if p.txid() == txid {
			return p, nil
		}
	}

	return nil, fmt.Errorf("%w: %v", ErrUnknownFunding, txid)
}

// rebuildCommitment builds c, a commitment on the current funding, again on
// another funding: same HTLCs, fee rate, height and keys, the funding's input
// and capacity, the balances moved by its deltas.
func (lc *LightningChannel) rebuildCommitment(c *commitment,
	keyRing *CommitmentKeyRing, funding commitFunding) (*commitment,
	error) {

	// Back to the balances before the commitment fee, the way computeView
	// starts from a previous commitment.
	ours, theirs := c.ourBalance, c.theirBalance
	fee := lnwire.NewMSatFromSatoshis(c.fee)
	if lc.channelState.IsInitiator {
		ours += fee
	} else {
		theirs += fee
	}

	view := &HtlcView{
		NextHeight: c.height,
		FeePerKw:   c.feePerKw,
		Updates: lntypes.Dual[[]*paymentDescriptor]{
			Local:  make([]*paymentDescriptor, len(c.outgoingHTLCs)),
			Remote: make([]*paymentDescriptor, len(c.incomingHTLCs)),
		},
	}
	for i := range c.outgoingHTLCs {
		htlc := c.outgoingHTLCs[i]
		view.Updates.Local[i] = &htlc
	}
	for i := range c.incomingHTLCs {
		htlc := c.incomingHTLCs[i]
		view.Updates.Remote[i] = &htlc
	}

	tx, err := lc.commitBuilder.createUnsignedCommitmentTx(
		ours, theirs, c.whoseCommit, c.feePerKw, c.height, view, view,
		keyRing, c, funding,
	)
	if err != nil {
		return nil, err
	}

	rebuilt := &commitment{
		height:         c.height,
		whoseCommit:    c.whoseCommit,
		messageIndices: c.messageIndices,
		ourHtlcIndex:   c.ourHtlcIndex,
		theirHtlcIndex: c.theirHtlcIndex,
		txn:            tx.txn,
		ourBalance:     tx.ourBalance,
		theirBalance:   tx.theirBalance,
		fee:            tx.fee,
		feePerKw:       c.feePerKw,
		dustLimit:      c.dustLimit,
		customBlob:     c.customBlob,
		outgoingHTLCs: make(
			[]paymentDescriptor, len(c.outgoingHTLCs),
		),
		incomingHTLCs: make(
			[]paymentDescriptor, len(c.incomingHTLCs),
		),
	}
	copy(rebuilt.outgoingHTLCs, c.outgoingHTLCs)
	copy(rebuilt.incomingHTLCs, c.incomingHTLCs)

	err = rebuilt.populateHtlcIndexes(lc.channelState.ChanType, tx.cltvs)
	if err != nil {
		return nil, err
	}

	return rebuilt, nil
}

// localKeyRing returns the key ring of our commitment at height.
func (lc *LightningChannel) localKeyRing(
	height uint64) (*CommitmentKeyRing, error) {

	secret, err := lc.channelState.RevocationProducer.AtIndex(height)
	if err != nil {
		return nil, err
	}
	point := input.ComputeCommitmentPoint(secret[:])

	return DeriveCommitmentKeys(
		point, lntypes.Local, lc.channelState.ChanType,
		&lc.channelState.LocalChanCfg, &lc.channelState.RemoteChanCfg,
	), nil
}

// remoteKeyRing returns the key ring of the peer's current commitment, the
// tail of its chain.
func (lc *LightningChannel) remoteKeyRing() (*CommitmentKeyRing, error) {
	point := lc.channelState.RemoteCurrentRevocation
	if point == nil {
		return nil, errors.New("no remote commitment point")
	}

	return DeriveCommitmentKeys(
		point, lntypes.Remote, lc.channelState.ChanType,
		&lc.channelState.LocalChanCfg, &lc.channelState.RemoteChanCfg,
	), nil
}

// quiescent reports whether the splice's own commitments can be exchanged:
// each chain holds one commitment and nothing waits to be signed.
func (lc *LightningChannel) quiescent() bool {
	return !lc.commitChains.Local.hasUnackedCommitment() &&
		!lc.commitChains.Remote.hasUnackedCommitment() &&
		!lc.oweCommitment(lntypes.Local) &&
		!lc.oweCommitment(lntypes.Remote)
}

// signCommitmentOn signs the peer's commitment remote, built on a pending
// splice's funding: the commitment signature and one per HTLC, in output
// order.
func (lc *LightningChannel) signCommitmentOn(ctx context.Context,
	p *pendingFunding, remote *commitment,
	keyRing *CommitmentKeyRing) (*CommitSigs, error) {

	var leaseExpiry uint32
	if lc.channelState.ChanType.HasLeaseExpiration() {
		leaseExpiry = lc.channelState.ThawHeight
	}
	sigBatch, _, cancelChan, err := genRemoteHtlcSigJobs(
		keyRing, lc.channelState, leaseExpiry, remote, lc.leafStore,
	)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(sigBatch, func(i, j SignJob) int {
		return cmp.Compare(i.OutputIndex, j.OutputIndex)
	})
	lc.sigPool.SubmitSignBatch(sigBatch)

	signDesc := *p.signDesc
	signDesc.SigHashes = input.NewTxSigHashesV0Only(remote.txn)
	rawSig, err := lc.Signer.SignOutputRaw(remote.txn, &signDesc)
	if err != nil {
		close(cancelChan)
		return nil, err
	}
	sig, err := lnwire.NewSigFromSignature(rawSig)
	if err != nil {
		close(cancelChan)
		return nil, err
	}

	htlcSigs := make([]lnwire.Sig, 0, len(sigBatch))
	for i := range sigBatch {
		var resp SignJobResp
		select {
		case resp = <-sigBatch[i].Resp:
		case <-ctx.Done():
			return nil, errQuit
		}
		if resp.Err != nil {
			close(cancelChan)
			return nil, resp.Err
		}
		htlcSigs = append(htlcSigs, resp.Sig)
	}

	return &CommitSigs{CommitSig: sig, HtlcSigs: htlcSigs}, nil
}

// verifyCommitmentOn checks the peer's signatures for our commitment local,
// built on a pending splice's funding, and records them on it.
func (lc *LightningChannel) verifyCommitmentOn(p *pendingFunding,
	local *commitment, keyRing *CommitmentKeyRing,
	sigs *CommitSigs) error {

	var leaseExpiry uint32
	if lc.channelState.ChanType.HasLeaseExpiration() {
		leaseExpiry = lc.channelState.ThawHeight
	}
	verifyJobs, _, err := genHtlcSigValidationJobs(
		lc.channelState, local, keyRing, sigs.HtlcSigs, leaseExpiry,
		lc.leafStore, fn.None[AuxSigner](), fn.None[[]byte](),
	)
	if err != nil {
		return err
	}
	cancelChan := make(chan struct{})
	verifyResps := lc.sigPool.SubmitVerifyBatch(verifyJobs, cancelChan)

	// The unified digest commits to the spent output's script, so the
	// fetcher carries the pending funding output.
	prevFetcher := txscript.NewCannedPrevOutputFetcher(
		p.fundingOutput.PkScript, p.fundingOutput.Value,
	)
	sigHash, err := txscript.CalcWitnessSigHash(
		p.signDesc.WitnessScript,
		txscript.NewTxSigHashes(local.txn, prevFetcher),
		CommitSigHashType(lc.channelState.ChanType), local.txn, 0,
		p.fundingOutput.Value,
	)
	if err != nil {
		close(cancelChan)
		return err
	}
	cSig, err := sigs.CommitSig.ToSignature()
	if err != nil {
		close(cancelChan)
		return err
	}
	if !cSig.Verify(sigHash, p.RemoteKey) {
		close(cancelChan)

		var txBytes bytes.Buffer
		_ = local.txn.Serialize(&txBytes)

		return &InvalidCommitSigError{
			commitHeight: local.height,
			commitSig:    sigs.CommitSig.ToSignatureBytes(),
			sigHash:      sigHash,
			commitTx:     txBytes.Bytes(),
		}
	}

	for range verifyJobs {
		if htlcErr := <-verifyResps; htlcErr != nil {
			close(cancelChan)

			return fmt.Errorf("htlc %d signature on splice %v: %w",
				htlcErr.HtlcIndex, p.txid(), htlcErr)
		}
	}

	local.sig = sigs.CommitSig.ToSignatureBytes()

	return nil
}

// SignSpliceCommitment signs the peer's current commitment on a pending
// splice's funding: the splice's own commitment_signed, sent once its
// transaction is agreed, at the same commitment number and without a
// revocation.
func (lc *LightningChannel) SignSpliceCommitment(ctx context.Context,
	txid chainhash.Hash) (*CommitSigs, error) {

	lc.Lock()
	defer lc.Unlock()

	if !lc.quiescent() {
		return nil, ErrNotQuiescent
	}
	p, err := lc.pendingFunding(txid)
	if err != nil {
		return nil, err
	}

	keyRing, err := lc.remoteKeyRing()
	if err != nil {
		return nil, err
	}
	tail := lc.commitChains.Remote.tail()
	remote, err := lc.rebuildCommitment(tail, keyRing, p.commitFunding())
	if err != nil {
		return nil, err
	}

	sigs, err := lc.signCommitmentOn(ctx, p, remote, keyRing)
	if err != nil {
		return nil, err
	}

	err = lc.channelState.UpdateSpliceRecord(txid,
		func(r *channeldb.SpliceRecord) error {
			r.RemoteTail = remote.toDiskCommit(lntypes.Remote)
			r.SpliceSig = lc.commitSigMsg(txid, sigs)

			return nil
		})
	if err != nil {
		return nil, err
	}
	p.remote[remote.height] = remote

	return sigs, nil
}

// ReceiveSpliceCommitment checks the peer's signatures for our current
// commitment on a pending splice's funding, the splice's own
// commitment_signed. Once it passes, the commitment on the new funding can be
// broadcast if the splice confirms.
func (lc *LightningChannel) ReceiveSpliceCommitment(txid chainhash.Hash,
	sigs *CommitSigs) error {

	lc.Lock()
	defer lc.Unlock()

	if !lc.quiescent() {
		return ErrNotQuiescent
	}
	p, err := lc.pendingFunding(txid)
	if err != nil {
		return err
	}

	tail := lc.commitChains.Local.tail()
	keyRing, err := lc.localKeyRing(tail.height)
	if err != nil {
		return err
	}
	local, err := lc.rebuildCommitment(tail, keyRing, p.commitFunding())
	if err != nil {
		return err
	}

	if err := lc.verifyCommitmentOn(p, local, keyRing, sigs); err != nil {
		return err
	}

	err = lc.channelState.UpdateSpliceRecord(txid,
		func(r *channeldb.SpliceRecord) error {
			r.LocalCommit = local.toDiskCommit(lntypes.Local)
			return nil
		})
	if err != nil {
		return err
	}
	p.local[local.height] = local

	return nil
}

// SignedSpliceCommitment returns our latest commitment on a pending splice's
// funding with the peer's signature: the transaction to publish if the
// splice confirms and the channel must be closed from it.
func (lc *LightningChannel) SignedSpliceCommitment(
	txid chainhash.Hash) (*wire.MsgTx, error) {

	lc.RLock()
	defer lc.RUnlock()

	p, err := lc.pendingFunding(txid)
	if err != nil {
		return nil, err
	}
	local, ok := p.local[lc.commitChains.Local.tail().height]
	if !ok || local.sig == nil {
		return nil, fmt.Errorf("no signed commitment on splice %v", txid)
	}

	signDesc := *p.signDesc

	return GetSignedCommitTx(SignedCommitTxInputs{
		CommitTx:  local.txn,
		CommitSig: local.sig,
		OurKey:    p.LocalKey,
		TheirKey:  keychain.KeyDescriptor{PubKey: p.RemoteKey},
		SignDesc:  &signDesc,
	}, lc.Signer)
}

// SpliceCommitSigs is a pending splice's member of a commitment batch.
type SpliceCommitSigs struct {
	// FundingTxid names the splice.
	FundingTxid chainhash.Hash

	*CommitSigs
}

// spliceRecord returns the database record of a pending splice's funding.
func (p *pendingFunding) spliceRecord() *channeldb.SpliceRecord {
	return &channeldb.SpliceRecord{
		OutPoint:    p.OutPoint,
		Capacity:    p.Capacity,
		LocalKey:    p.LocalKey,
		RemoteKey:   p.RemoteKey,
		LocalDelta:  p.LocalDelta,
		RemoteDelta: p.RemoteDelta,
	}
}

// commitSigMsg returns signatures as the commitment_signed that carries them
// for a splice's funding.
func (lc *LightningChannel) commitSigMsg(txid chainhash.Hash,
	sigs *CommitSigs) *lnwire.CommitSig {

	return &lnwire.CommitSig{
		ChanID: lnwire.NewChanIDFromOutPoint(
			lc.channelState.FundingOutpoint,
		),
		CommitSig:   sigs.CommitSig,
		HtlcSigs:    sigs.HtlcSigs,
		FundingTxid: fn.Some(txid),
	}
}

// signPendingFundings signs the peer's next commitment, remote, on every
// pending splice's funding, in the set's order. Nothing is recorded: the
// caller persists the results with the commitment step.
func (lc *LightningChannel) signPendingFundings(ctx context.Context,
	remote *commitment, keyRing *CommitmentKeyRing) ([]SpliceCommitSigs,
	[]*commitment, error) {

	var (
		sigs    []SpliceCommitSigs
		commits []*commitment
	)
	for _, p := range lc.pendingFundings {
		c, err := lc.rebuildCommitment(remote, keyRing, p.commitFunding())
		if err != nil {
			return nil, nil, fmt.Errorf("splice %v: %w", p.txid(),
				err)
		}
		s, err := lc.signCommitmentOn(ctx, p, c, keyRing)
		if err != nil {
			return nil, nil, err
		}
		sigs = append(sigs, SpliceCommitSigs{
			FundingTxid: p.txid(), CommitSigs: s,
		})
		commits = append(commits, c)
	}

	return sigs, commits, nil
}

// spliceRemoteWrites returns the writes recording the peer's next
// commitments on the pending splices' fundings, and our signatures for them.
func (lc *LightningChannel) spliceRemoteWrites(sigs []SpliceCommitSigs,
	commits []*commitment) []channeldb.SpliceCommitWrite {

	writes := make([]channeldb.SpliceCommitWrite, len(sigs))
	for i, s := range sigs {
		writes[i] = channeldb.SpliceCommitWrite{
			Txid:         s.FundingTxid,
			RemoteTip:    commits[i].toDiskCommit(lntypes.Remote),
			RemoteTipSig: lc.commitSigMsg(s.FundingTxid, s.CommitSigs),
		}
	}

	return writes
}

// checkBatch checks that a batch's splice members name exactly the pending
// splices, each once. Anything else is refused before any state changes.
// ErrSpliceBatchMismatch is a commitment batch with a signature for more or
// fewer pending splices than the channel has: the two sides disagree on the
// set, as when one dropped a splice before the other. Checked before
// anything is accepted, so the link drops the connection rather than force
// closing; the retransmission after the reconnection agrees once both sides
// have done the same.
var ErrSpliceBatchMismatch = errors.New("commitment batch doesn't match " +
	"the pending splices")

func (lc *LightningChannel) checkBatch(sigs []SpliceCommitSigs) error {
	if len(sigs) != len(lc.pendingFundings) {
		return fmt.Errorf("%w: %d splice signatures for %d pending "+
			"splices", ErrSpliceBatchMismatch, len(sigs),
			len(lc.pendingFundings))
	}

	seen := make(map[chainhash.Hash]bool, len(sigs))
	for _, s := range sigs {
		if s.CommitSigs == nil {
			return fmt.Errorf("no signatures for splice %v",
				s.FundingTxid)
		}
		if seen[s.FundingTxid] {
			return fmt.Errorf("splice %v signed twice in a batch",
				s.FundingTxid)
		}
		seen[s.FundingTxid] = true

		if _, err := lc.pendingFunding(s.FundingTxid); err != nil {
			return err
		}
	}

	return nil
}

// verifyPendingFundings checks the peer's signatures for our next
// commitment, local, on every pending splice's funding, and returns those
// commitments in the set's order with the signatures on them.
func (lc *LightningChannel) verifyPendingFundings(local *commitment,
	keyRing *CommitmentKeyRing, sigs []SpliceCommitSigs) ([]*commitment,
	error) {

	byTxid := make(map[chainhash.Hash]*CommitSigs, len(sigs))
	for _, s := range sigs {
		byTxid[s.FundingTxid] = s.CommitSigs
	}

	commits := make([]*commitment, len(lc.pendingFundings))
	for i, p := range lc.pendingFundings {
		c, err := lc.rebuildCommitment(local, keyRing, p.commitFunding())
		if err != nil {
			return nil, fmt.Errorf("splice %v: %w", p.txid(), err)
		}
		err = lc.verifyCommitmentOn(p, c, keyRing, byTxid[p.txid()])
		if err != nil {
			return nil, err
		}
		commits[i] = c
	}

	return commits, nil
}

// requireAllSigned refuses to go on unless we hold the peer's signatures for
// our commitment at height on every pending splice's funding: revoking the
// previous state without them would leave a splice that confirms without a
// commitment we can publish.
func (lc *LightningChannel) requireAllSigned(height uint64) error {
	for _, p := range lc.pendingFundings {
		c, ok := p.local[height]
		if !ok || c.sig == nil {
			return fmt.Errorf("no signed commitment at height %d "+
				"on splice %v", height, p.txid())
		}
	}

	return nil
}

// spliceLocalWrites returns the writes recording our commitments at height
// on the pending splices' fundings.
func (lc *LightningChannel) spliceLocalWrites(
	height uint64) []channeldb.SpliceCommitWrite {

	writes := make([]channeldb.SpliceCommitWrite, len(lc.pendingFundings))
	for i, p := range lc.pendingFundings {
		writes[i] = channeldb.SpliceCommitWrite{
			Txid:        p.txid(),
			LocalCommit: p.local[height].toDiskCommit(lntypes.Local),
		}
	}

	return writes
}

// spliceRevocationWrites returns the writes moving the peer's commitments at
// height on the pending splices' fundings into their revocation logs, with
// their own output indexes.
func (lc *LightningChannel) spliceRevocationWrites(preimage *chainhash.Hash,
	height uint64) ([]channeldb.SpliceCommitWrite, error) {

	writes := make([]channeldb.SpliceCommitWrite, len(lc.pendingFundings))
	for i, p := range lc.pendingFundings {
		c, ok := p.remote[height]
		if !ok {
			return nil, fmt.Errorf("no commitment at height %d on "+
				"splice %v to revoke", height, p.txid())
		}
		ours, theirs, err := findOutputIndexesIn(
			preimage, lc.channelState,
			*c.toDiskCommit(lntypes.Remote), lc.leafStore,
		)
		if err != nil {
			return nil, err
		}
		writes[i] = channeldb.SpliceCommitWrite{
			Txid:             p.txid(),
			OurOutputIndex:   ours,
			TheirOutputIndex: theirs,
		}
	}

	for _, r := range lc.retiredFundings {
		c, ok := r.remote[height]
		if !ok {
			continue
		}
		ours, theirs, err := findOutputIndexesIn(
			preimage, lc.channelState, *c, lc.leafStore,
		)
		if err != nil {
			return nil, err
		}
		writes = append(writes, channeldb.SpliceCommitWrite{
			Txid:             r.txid,
			OurOutputIndex:   ours,
			TheirOutputIndex: theirs,
		})
	}

	return writes, nil
}

// pruneFundingCommits forgets the pending splices' commitments below the
// tails of both chains.
func (lc *LightningChannel) pruneFundingCommits() {
	localTail := lc.commitChains.Local.tail().height
	remoteTail := lc.commitChains.Remote.tail().height
	for _, p := range lc.pendingFundings {
		for h := range p.local {
			if h < localTail {
				delete(p.local, h)
			}
		}
		for h := range p.remote {
			if h < remoteTail {
				delete(p.remote, h)
			}
		}
	}

	kept := lc.retiredFundings[:0]
	for _, r := range lc.retiredFundings {
		for h := range r.remote {
			if h < remoteTail {
				delete(r.remote, h)
			}
		}
		if len(r.remote) > 0 {
			kept = append(kept, r)
		}
	}
	lc.retiredFundings = kept
}

// restorePendingFundings loads the channel's pending splices after a
// restart. Their commitments are rebuilt from the restored chains, checked
// against the stored ones, and given back their signatures.
func (lc *LightningChannel) restorePendingFundings() error {
	if lc.channelState.Db == nil {
		return nil
	}
	records, err := lc.channelState.SpliceRecords()
	if err != nil {
		return err
	}

	for _, r := range records {
		if r.Retired {
			retired := &retiredFunding{
				txid: r.Txid(),
				remote: make(
					map[uint64]*channeldb.ChannelCommitment,
				),
			}
			for _, c := range []*channeldb.ChannelCommitment{
				r.RemoteTail, r.RemoteTip,
			} {
				if c != nil {
					retired.remote[c.CommitHeight] = c
				}
			}
			lc.retiredFundings = append(lc.retiredFundings, retired)

			continue
		}

		p, err := lc.newPendingFunding(PendingFunding{
			OutPoint: r.OutPoint, Capacity: r.Capacity,
			LocalKey: r.LocalKey, RemoteKey: r.RemoteKey,
			LocalDelta: r.LocalDelta, RemoteDelta: r.RemoteDelta,
		})
		if err != nil {
			return err
		}

		restore := func(stored *channeldb.ChannelCommitment,
			base *commitment, keyRing *CommitmentKeyRing,
			into map[uint64]*commitment) error {

			if stored == nil {
				return nil
			}
			if stored.CommitHeight != base.height {
				return fmt.Errorf("splice %v commitment at "+
					"height %d, chain at %d", p.txid(),
					stored.CommitHeight, base.height)
			}
			c, err := lc.rebuildCommitment(
				base, keyRing, p.commitFunding(),
			)
			if err != nil {
				return err
			}
			if c.txn.TxHash() != stored.CommitTx.TxHash() {
				return fmt.Errorf("splice %v commitment at "+
					"height %d doesn't rebuild", p.txid(),
					base.height)
			}
			c.sig = stored.CommitSig
			if err := attachHtlcSigs(c, stored); err != nil {
				return err
			}
			into[c.height] = c

			return nil
		}

		localTail := lc.commitChains.Local.tail()
		keyRing, err := lc.localKeyRing(localTail.height)
		if err != nil {
			return err
		}
		err = restore(r.LocalCommit, localTail, keyRing, p.local)
		if err != nil {
			return err
		}

		keyRing, err = lc.remoteKeyRing()
		if err != nil {
			return err
		}
		remoteTail := lc.commitChains.Remote.tail()
		err = restore(r.RemoteTail, remoteTail, keyRing, p.remote)
		if err != nil {
			return err
		}

		remoteTip := lc.commitChains.Remote.tip()
		switch {
		case remoteTip != remoteTail:
			if r.RemoteTip == nil {
				return fmt.Errorf("splice %v without the "+
					"peer's pending commitment", p.txid())
			}
			nextPoint, err := lc.channelState.
				RemoteNextRevocation.UnwrapOrErr(
				ErrNoNextRevocation,
			)
			if err != nil {
				return err
			}
			keyRing = DeriveCommitmentKeys(
				&nextPoint,
				lntypes.Remote, lc.channelState.ChanType,
				&lc.channelState.LocalChanCfg,
				&lc.channelState.RemoteChanCfg,
			)
			err = restore(r.RemoteTip, remoteTip, keyRing, p.remote)
			if err != nil {
				return err
			}

		case r.RemoteTip != nil:
			return fmt.Errorf("splice %v has a pending commitment "+
				"the channel doesn't", p.txid())
		}

		lc.pendingFundings = append(lc.pendingFundings, p)
	}

	return nil
}

// checkPendingFundingBalances applies validateCommitmentSanity's fee and
// reserve checks on each pending splice's funding, where both balances move
// by the splice's contributions. ours and theirs are the balances before the
// commitment fee; the initial balances are the commitment chain tip's.
// ErrSpliceReserve is ErrBelowChanReserve on a pending splice's funding
// only, the reserve or the commitment fee: a peer checking what it can
// afford against the current funding, as the Core Lightning port does for a
// fee update, can send a commitment that keeps the reserve there and not on
// the splice's, where its balance is lower. Refused all the same; the link disconnects rather than force
// closing, as nothing invalid was accepted.
var ErrSpliceReserve = fmt.Errorf("%w on a pending splice",
	ErrBelowChanReserve)

func (lc *LightningChannel) checkPendingFundingBalances(ours,
	theirs, ourInitial, theirInitial lnwire.MilliSatoshi,
	commitWeight lntypes.WeightUnit, feePerKw chainfee.SatPerKWeight,
	buffer BufferType, lenience reserveLenience, ourAdd bool) error {

	for _, p := range lc.pendingFundings {
		f := p.commitFunding()
		localRes, remoteRes := lc.fundingReserves(f)
		ourReserve := lnwire.NewMSatFromSatoshis(localRes)
		theirReserve := lnwire.NewMSatFromSatoshis(remoteRes)
		ob, tb, err := f.applyDeltas(ours, theirs)
		if err != nil {
			return fmt.Errorf("%w: splice %v: %w", ErrSpliceReserve,
				p.txid(), err)
		}
		oi, ti, err := f.applyDeltas(ourInitial, theirInitial)
		if err != nil {
			return fmt.Errorf("%w: splice %v: %w", ErrSpliceReserve,
				p.txid(), err)
		}

		// The opener pays the fee, with the buffer only when that is
		// us, as on the current funding.
		if lc.channelState.IsInitiator {
			ob, _, _, err = lc.applyCommitFee(
				ob, commitWeight, feePerKw, buffer,
			)
		} else {
			tb, _, _, err = lc.applyCommitFee(
				tb, commitWeight, feePerKw, NoBuffer,
			)
		}
		if err != nil {
			return fmt.Errorf("%w: splice %v: %w", ErrSpliceReserve,
				p.txid(), err)
		}

		// An add of ours keeps the sending floor on this funding.
		if ourAdd {
			if err := lc.floorAllows(p.txid(), ob, oi, tb, ti); err != nil {
				return fmt.Errorf("%w: splice %v: %w",
					ErrSpliceReserve, p.txid(), err)
			}
		}

		// The splice reserves owed leniency apply here as on the
		// current funding.
		ourOK, theirOK := reservesAllow(ob, oi, tb, ti,
			localRes, remoteRes)
		if (!ourOK || !theirOK) &&
			lc.spliceLenientAllows(lenience, ob, oi, tb, ti) {

			continue
		}

		switch {
		case ob < oi && ob < ourReserve:
			return fmt.Errorf("%w: our balance below chan reserve "+
				"on splice %v", ErrSpliceReserve, p.txid())

		case tb < ti && tb < theirReserve:
			return fmt.Errorf("%w: their balance below chan "+
				"reserve on splice %v", ErrSpliceReserve,
				p.txid())
		}
	}

	return nil
}

// minAvailableOnPendingFundings lowers available, our balance available for
// a new HTLC, to the least of it on every pending splice's funding, on both
// commitments.
func (lc *LightningChannel) minAvailableOnPendingFundings(view *HtlcView,
	buffer BufferType, available lnwire.MilliSatoshi) lnwire.MilliSatoshi {

	for _, p := range lc.pendingFundings {
		for _, whose := range []lntypes.ChannelParty{
			lntypes.Local, lntypes.Remote,
		} {
			b, _ := lc.availableCommitmentBalanceOn(
				view, whose, buffer, p.commitFunding(),
			)
			if b < available {
				available = b
			}
		}
	}

	return available
}

// LockPendingFunding completes a splice once both sides have sent and
// received splice_locked for it: its funding output becomes the channel's,
// the commitments on it replace the current ones, and every other pending
// splice is dropped (they spend the same output and can't confirm). The
// database moves in one transaction, before anything is signed for the new
// funding alone. scid is the splice's short channel id.
func (lc *LightningChannel) LockPendingFunding(txid chainhash.Hash,
	scid lnwire.ShortChannelID) error {

	lc.Lock()
	defer lc.Unlock()

	p, err := lc.pendingFunding(txid)
	if err != nil {
		return err
	}

	// Every commitment in both chains must exist on the new funding.
	replacement := func(chain *commitmentChain,
		on map[uint64]*commitment) (map[*fn.Node[*commitment]]*commitment,
		error) {

		swap := make(map[*fn.Node[*commitment]]*commitment)
		for e := chain.commitments.Front(); e != nil; e = e.Next() {
			c, ok := on[e.Value.height]
			if !ok {
				return nil, fmt.Errorf("no commitment at "+
					"height %d on splice %v",
					e.Value.height, txid)
			}
			swap[e] = c
		}

		return swap, nil
	}
	localSwap, err := replacement(lc.commitChains.Local, p.local)
	if err != nil {
		return err
	}
	remoteSwap, err := replacement(lc.commitChains.Remote, p.remote)
	if err != nil {
		return err
	}
	if c := p.local[lc.commitChains.Local.tail().height]; c.sig == nil {
		return fmt.Errorf("commitment on splice %v not signed", txid)
	}

	remoteTail := lc.commitChains.Remote.tail()
	lock := channeldb.SpliceLock{
		Funding: channeldb.SpliceFunding{
			OutPoint: p.OutPoint, Scid: scid,
		},
		Capacity:         p.Capacity,
		LocalMultiSigKey: p.LocalKey,
		RemoteMultiSigKey: keychain.KeyDescriptor{
			PubKey: p.RemoteKey,
		},
		LocalCommit: p.local[lc.commitChains.Local.tail().height].
			toDiskCommit(lntypes.Local),
		RemoteCommit: p.remote[remoteTail.height].toDiskCommit(
			lntypes.Remote,
		),
	}
	if lc.commitChains.Remote.hasUnackedCommitment() {
		lock.RemoteTip = p.remote[lc.commitChains.Remote.tip().height].
			toDiskCommit(lntypes.Remote)
	}
	previous := lc.channelState.CurrentFundingOutpoint().Hash
	retired := &retiredFunding{
		txid:   previous,
		remote: make(map[uint64]*channeldb.ChannelCommitment),
	}
	for e := lc.commitChains.Remote.commitments.Front(); e != nil; e = e.Next() {
		retired.remote[e.Value.height] = e.Value.toDiskCommit(
			lntypes.Remote,
		)
	}

	if err := lc.channelState.LockSplice(lock); err != nil {
		return err
	}
	lc.retiredFundings = append(lc.retiredFundings, retired)

	for e, c := range localSwap {
		e.Value = c
	}
	for e, c := range remoteSwap {
		e.Value = c
	}
	if lc.obsoleteFundings == nil {
		lc.obsoleteFundings = make(map[chainhash.Hash]bool)
	}
	lc.obsoleteFundings[previous] = true
	// The other transactions of the splice the lock retired, as their
	// records were: their commitments are logged as they are revoked.
	// The lock is written: unable to read them, the switch in memory is
	// finished all the same (left half done, the next commitments named
	// the new funding twice and were signed with the old one's key), and
	// they are logged from the next start, which reads them again.
	records, err := lc.channelState.SpliceRecords()
	if err != nil {
		lc.log.Errorf("Unable to read splices after locking %v, their "+
			"commitments logged from the next start: %v", txid,
			err)
	}
	retiredRecords := make(map[chainhash.Hash]bool)
	for _, r := range records {
		if r.Retired {
			retiredRecords[r.Txid()] = true
		}
	}
	for _, other := range lc.pendingFundings {
		if other != p {
			lc.obsoleteFundings[other.txid()] = true
			if retiredRecords[other.txid()] {
				lc.retireFunding(other)
			}
		}
	}
	lc.pendingFundings = nil
	lc.Capacity = p.Capacity

	// Prototype (per-funding reserves): the commitments left are the
	// splice's, held to its reserve since negotiation, so the channel
	// takes it up at once, and records it as the one in force so the
	// next connection sees no change.
	r := lc.spliceReserveFor(p.Capacity)
	lc.channelState.SetChanReserves(r, r)
	lc.spliceFloor = nil
	err = lc.channelState.UpdateSpliceReserves(
		func(rec *channeldb.SpliceReserves) bool {
			if rec.InForceLocal == r && rec.InForceRemote == r {
				return false
			}
			rec.InForceLocal, rec.InForceRemote = r, r

			return true
		},
	)
	if err != nil {
		lc.log.Errorf("unable to record splice reserves: %v", err)
	}
	lc.log.Infof("splice reserves: %v each side from the lock of %v "+
		"(per-funding prototype)", r, txid)

	return lc.createSignDesc()
}

// SpliceRestoreError returns why the channel's pending splices couldn't be
// restored, if they couldn't: the channel must not be updated, only closed.
func (lc *LightningChannel) SpliceRestoreError() error {
	lc.RLock()
	defer lc.RUnlock()

	return lc.spliceRestoreErr
}

// IsObsoleteFunding reports whether txid names a funding a locked splice
// replaced: the channel's previous funding, or another splice that was
// pending when one locked. A batch from the peer may still carry a
// commitment_signed for it, which is ignored.
func (lc *LightningChannel) IsObsoleteFunding(txid chainhash.Hash) bool {
	lc.RLock()
	defer lc.RUnlock()

	return lc.obsoleteFundings[txid]
}

// loadObsoleteFundings marks the fundings the channel moved away from as
// obsolete, after a restart.
func (lc *LightningChannel) loadObsoleteFundings() error {
	if lc.channelState.Db == nil {
		return nil
	}
	prev, err := lc.channelState.PreviousFundings()
	if err != nil {
		return err
	}
	if lc.obsoleteFundings == nil {
		lc.obsoleteFundings = make(map[chainhash.Hash]bool)
	}
	for _, f := range prev {
		lc.obsoleteFundings[f.OutPoint.Hash] = true
	}

	// The splice transactions dropped once their commitments were
	// exchanged: a batch the peer signed before learning it, or
	// retransmits after a restart, may still name one.
	dropped, err := lc.channelState.DroppedSplices()
	if err != nil {
		return err
	}
	for _, txid := range dropped {
		lc.obsoleteFundings[txid] = true
	}

	return nil
}

// retransmittedCommitSigs returns the messages that carried the pending
// commitment in diff: its commitment_signed, or the batch it went out in
// while splices were pending, rebuilt from the splices' records.
func (lc *LightningChannel) retransmittedCommitSigs(
	diff *channeldb.CommitDiff) ([]lnwire.Message, error) {

	records, err := lc.channelState.SpliceRecords()
	if err != nil {
		return nil, err
	}

	var members []lnwire.Message
	for _, r := range records {
		if r.RemoteTipSig == nil || r.RemoteTip == nil ||
			r.RemoteTip.CommitHeight != diff.Commitment.CommitHeight {

			continue
		}
		members = append(members, r.RemoteTipSig)
	}
	if len(members) == 0 {
		return []lnwire.Message{diff.CommitSig}, nil
	}

	msgs := []lnwire.Message{
		&lnwire.StartBatch{
			ChannelID: diff.CommitSig.ChanID,
			BatchSize: uint16(1 + len(members)),
			BatchMessageType: fn.Some(
				lnwire.MessageType(lnwire.MsgCommitSig),
			),
		},
		diff.CommitSig,
	}

	return append(msgs, members...), nil
}

// SpliceCommitReceived reports whether the peer's commitment_signed for a
// pending splice's own commitment has been received: our commitment on its
// funding at the current height is signed. Any later commitment_signed
// naming that funding belongs to a batch, or follows the splice's lock.
func (lc *LightningChannel) SpliceCommitReceived(txid chainhash.Hash) bool {
	lc.RLock()
	defer lc.RUnlock()

	p, err := lc.pendingFunding(txid)
	if err != nil {
		return false
	}
	local, ok := p.local[lc.commitChains.Local.tail().height]

	return ok && local.sig != nil
}

// requireExchanged refuses a commitment step until every pending splice's
// own commitments have been exchanged both ways at the current heights.
func (lc *LightningChannel) requireExchanged() error {
	localTail := lc.commitChains.Local.tail().height
	remoteTail := lc.commitChains.Remote.tail().height
	for _, p := range lc.pendingFundings {
		local, ok := p.local[localTail]
		if !ok || local.sig == nil {
			return fmt.Errorf("%w: splice %v", ErrSpliceNotExchanged,
				p.txid())
		}
		if _, ok := p.remote[remoteTail]; !ok {
			return fmt.Errorf("%w: splice %v", ErrSpliceNotExchanged,
				p.txid())
		}
	}

	return nil
}

// retireFunding keeps the peer's commitments on a pending splice that is
// dropped, from the tail of its chain on, as its record keeps them: each is
// logged when the peer revokes it, since a reorganisation could still
// confirm the splice.
func (lc *LightningChannel) retireFunding(p *pendingFunding) {
	retired := &retiredFunding{
		txid:   p.txid(),
		remote: make(map[uint64]*channeldb.ChannelCommitment),
	}
	tail := lc.commitChains.Remote.tail().height
	for h, c := range p.remote {
		if h >= tail {
			retired.remote[h] = c.toDiskCommit(lntypes.Remote)
		}
	}
	if len(retired.remote) > 0 {
		lc.retiredFundings = append(lc.retiredFundings, retired)
	}
}

// RemovePendingFunding drops a pending splice that will never lock: one
// aborted before our tx_signatures, or one that can no longer confirm. A
// commitment_signed the peer still sends for it in a batch is ignored.
func (lc *LightningChannel) RemovePendingFunding(txid chainhash.Hash) error {
	lc.Lock()
	defer lc.Unlock()

	p, err := lc.pendingFunding(txid)
	if err != nil {
		return err
	}
	retired, err := lc.channelState.RetireSpliceRecord(txid)
	if err != nil {
		return err
	}
	if retired {
		lc.retireFunding(p)
	}

	kept := lc.pendingFundings[:0]
	for _, p := range lc.pendingFundings {
		if p.txid() != txid {
			kept = append(kept, p)
		}
	}
	lc.pendingFundings = kept

	if lc.obsoleteFundings == nil {
		lc.obsoleteFundings = make(map[chainhash.Hash]bool)
	}
	lc.obsoleteFundings[txid] = true

	return nil
}

// attachHtlcSigs gives a rebuilt commitment of ours back the peer's HTLC
// signatures from its stored copy: without them its second-level
// transactions can't be signed, and a force close from it fails.
func attachHtlcSigs(c *commitment, stored *channeldb.ChannelCommitment) error {
	type key struct {
		incoming bool
		index    uint64
	}
	sigs := make(map[key][]byte)
	for _, h := range stored.Htlcs {
		if len(h.Signature) > 0 {
			sigs[key{h.Incoming, h.HtlcIndex}] = h.Signature
		}
	}

	attach := func(htlcs []paymentDescriptor, incoming bool) error {
		for i := range htlcs {
			b, ok := sigs[key{incoming, htlcs[i].HtlcIndex}]
			if !ok {
				continue
			}
			sig, err := ecdsa.ParseDERSignature(b)
			if err != nil {
				return fmt.Errorf("htlc %d signature: %w",
					htlcs[i].HtlcIndex, err)
			}
			htlcs[i].sig = sig
		}

		return nil
	}
	if err := attach(c.outgoingHTLCs, false); err != nil {
		return err
	}

	return attach(c.incomingHTLCs, true)
}

// SpliceCommitSig returns our commitment_signed for a pending splice's own
// transaction, as first sent, to send again when the peer asks for it on
// reconnecting.
func (lc *LightningChannel) SpliceCommitSig(
	txid chainhash.Hash) (*lnwire.CommitSig, error) {

	lc.RLock()
	defer lc.RUnlock()

	if _, err := lc.pendingFunding(txid); err != nil {
		return nil, err
	}
	records, err := lc.channelState.SpliceRecords()
	if err != nil {
		return nil, err
	}
	for _, r := range records {
		if r.Txid() == txid && r.SpliceSig != nil {
			return r.SpliceSig, nil
		}
	}

	return nil, fmt.Errorf("no commitment_signed sent for splice %v",
		txid)
}

// spliceAnchorResolutions returns the anchor resolutions of the commitments
// on each pending splice's funding output: the same commitments as the
// channel's, so the same keys, but anchored with the splice's funding key.
// pendingRemote is nil without a remote pending commitment.
//
// NOTE: must be called with lc's lock held.
func (lc *LightningChannel) spliceAnchorResolutions(local, remote,
	pendingRemote *CommitmentKeyRing) ([]*AnchorResolutions, error) {

	if !lc.channelState.ChanType.HasAnchors() {
		return nil, nil
	}

	var all []*AnchorResolutions
	for _, p := range lc.pendingFundings {
		view := lc.channelState.Copy()
		view.LocalChanCfg.MultiSigKey = p.LocalKey
		view.RemoteChanCfg.MultiSigKey = keychain.KeyDescriptor{
			PubKey: p.RemoteKey,
		}

		var (
			res AnchorResolutions
			err error
		)
		localHeight := lc.commitChains.Local.tail().height
		if c, ok := p.local[localHeight]; ok {
			res.Local, err = NewAnchorResolution(
				view, c.txn, local, lntypes.Local,
			)
			if err != nil {
				return nil, err
			}
		}
		remoteHeight := lc.commitChains.Remote.tail().height
		if c, ok := p.remote[remoteHeight]; ok {
			res.Remote, err = NewAnchorResolution(
				view, c.txn, remote, lntypes.Remote,
			)
			if err != nil {
				return nil, err
			}
		}
		tipHeight := lc.commitChains.Remote.tip().height
		c, ok := p.remote[tipHeight]
		if pendingRemote != nil && tipHeight != remoteHeight && ok {
			res.RemotePending, err = NewAnchorResolution(
				view, c.txn, pendingRemote, lntypes.Remote,
			)
			if err != nil {
				return nil, err
			}
		}

		all = append(all, &res)
	}

	return all, nil
}

// ApplySpliceReserves sets a spliced channel's reserves, both sides', to
// those after its splices (channeldb.OpenChannel.SpliceReserve), at each
// connection, before its channel_reestablish. Not at a lock, and not after a
// tx_abort exchange: the Core Lightning port keeps the reserves it had until
// the next channel_reestablish (bolts#15), and a switch here at a tx_abort
// would leave the two holding each other to different reserves after an
// aborted RBF. A channel never spliced keeps those of its opening.
//
// When the reserves differ from those applied at the channel's last
// connection, those stay acceptable for what the peer sends until the
// leniency BOLT 2 asks for is over (see spliceLenient): updates the peer
// sends again on reconnecting were added under them. Recorded, so a restart
// keeps it.
func (lc *LightningChannel) ApplySpliceReserves() {
	lc.Lock()
	defer lc.Unlock()

	// What is kept for one connection only starts again.
	lc.spliceSwitchConn = false
	lc.spliceSubst = nil
	lc.spliceFloor = nil

	rec, found, err := lc.channelState.FetchSpliceReserves()
	if err != nil {
		lc.log.Errorf("unable to read splice reserves: %v", err)
	}

	// A channel never spliced keeps those of its opening, each side's,
	// as recorded the first time; they are recorded all the same, so the
	// first splice's change is seen at the connection after it locks.
	if !found {
		rec.OpeningLocal, rec.OpeningRemote = lc.channelState.Reserves()
	}
	local, remote := rec.OpeningLocal, rec.OpeningRemote
	reserve, spliced := lc.channelState.SpliceReserve()
	if spliced {
		local, remote = reserve, reserve
	}
	lc.channelState.SetChanReserves(local, remote)
	if err != nil {
		return
	}

	// A spliced channel with no record last connected before they were
	// kept, when its reserves were those of its current funding, or of
	// the one before it if the last splice locked during that
	// connection. Not knowing which, the one before it is taken as the
	// reserves applied then: at worst one entry of leniency that wasn't
	// needed, for this connection and the next until the peer's first
	// commitment_signed there, and a floor of those reserves for our own
	// updates on this connection, rather than refusing an update it sends
	// again under them.
	if !found && spliced {
		if prev, ok := lc.previousFundingReserve(); ok {
			rec.InForceLocal, rec.InForceRemote = prev, prev
			found = true
		}
	}

	lc.recordReservesLocked(rec, found, local, remote)
}

// previousFundingReserve is the reserve of the funding the channel's last
// splice replaced, as SpliceReserve would have given it: 1% of its capacity,
// or the opener's dust limit if more.
func (lc *LightningChannel) previousFundingReserve() (btcutil.Amount, bool) {
	prevs, err := lc.channelState.PreviousFundings()
	if err != nil {
		lc.log.Errorf("unable to read previous fundings: %v", err)

		return 0, false
	}
	current := lc.channelState.CurrentFundingOutpoint()
	for _, p := range prevs {
		if p.LockedTo != current {
			continue
		}
		return lc.spliceReserveFor(p.Capacity), true
	}

	return 0, false
}

// spliceReserveFor is the reserve, each side's, of a splice transaction of
// the capacity given: 1% of it, or the opener's dust limit if more.
func (lc *LightningChannel) spliceReserveFor(
	capacity btcutil.Amount) btcutil.Amount {

	dust := lc.channelState.RemoteChanCfg.DustLimit
	if lc.channelState.IsInitiator {
		dust = lc.channelState.LocalChanCfg.DustLimit
	}

	return max(capacity/100, dust)
}

// clearSpliceLenienceLocked ends the leniency for earlier splice reserves at
// once, whether or not the peer's commitment_signed came in. Called with the
// channel's lock held.
func (lc *LightningChannel) clearSpliceLenienceLocked() {
	// On the connection at which the reserves changed, a peer that applies
	// reserves as the channel loads is still on the set in force before
	// the change for the rest of it, splice or no splice. That one set is
	// kept for this connection, in memory only, and the record is cleared
	// as for any splice, so nothing stacks and the next connection holds
	// the peer to the current reserves.
	var keep []channeldb.ReservePair
	switchConn := lc.spliceSwitchConn && len(lc.spliceLenient) > 0
	if switchConn {
		keep = lc.spliceLenient[len(lc.spliceLenient)-1:]
	}

	lc.spliceSwitchConn = false
	if len(lc.spliceLenient) == 0 {
		return
	}
	lc.spliceLenientCS = true
	lc.endSpliceLenience()

	if switchConn {
		lc.spliceLenient = keep
		lc.spliceLenientCS = false
		lc.spliceLenientCSSaved = false
		lc.spliceSwitchConn = true
	}
}

// recordReservesLocked records the reserves just applied, and, when they
// differ from those applied before, keeps the earlier ones acceptable for
// what the peer sends (spliceLenient). Called with the channel's lock held.
func (lc *LightningChannel) recordReservesLocked(rec channeldb.SpliceReserves,
	found bool, local, remote btcutil.Amount) {

	changed := !found || rec.InForceLocal != local ||
		rec.InForceRemote != remote

	// Not recorded yet (a channel last connected before this release):
	// what it applied then isn't known, so nothing to be lenient about.
	if found && changed {
		rec.Lenient = append(rec.Lenient, channeldb.ReservePair{
			Local: rec.InForceLocal, Remote: rec.InForceRemote,
		})
		rec.PeerCommitSeen = false

		// The earlier reserves are also our own floor on this
		// connection, and what the peer sends is held to them for all
		// of it (spliceSwitchConn).
		lc.spliceSwitchConn = true
		lc.spliceFloor = append(lc.spliceFloor, reserveFloor{
			local: rec.InForceLocal, remote: rec.InForceRemote,
		})
		lc.log.Infof("splice reserves now %v/%v (were %v/%v): what "+
			"the earlier ones allowed is accepted from the peer on "+
			"this connection and until its next commitment on a "+
			"later one, and our own updates keep both", local,
			remote, rec.InForceLocal, rec.InForceRemote)
	}
	if changed {
		rec.InForceLocal, rec.InForceRemote = local, remote
		if err := lc.channelState.PutSpliceReserves(rec); err != nil {
			lc.log.Errorf("unable to record splice reserves: %v",
				err)
		}
	}

	if n := len(rec.Lenient); n > channeldb.MaxLenientReserves {
		rec.Lenient = rec.Lenient[n-channeldb.MaxLenientReserves:]
	}
	lc.spliceLenient = rec.Lenient
	lc.spliceLenientCS = rec.PeerCommitSeen
	lc.spliceLenientCSSaved = rec.PeerCommitSeen
}

// saveSplicePeerCommit records that the peer's first commitment_signed since
// the reserves changed is in, so a reconnection doesn't give its later
// updates the earlier reserves again. Called with the channel's lock held.
func (lc *LightningChannel) saveSplicePeerCommit() {
	// On the connection that changed the reserves it doesn't count: the
	// peer may still be sending under the earlier ones.
	if len(lc.spliceLenient) == 0 || !lc.spliceLenientCS ||
		lc.spliceLenientCSSaved || lc.spliceSwitchConn {

		return
	}

	rec, found, err := lc.channelState.FetchSpliceReserves()
	if err != nil || !found {
		lc.log.Errorf("unable to read splice reserves: found=%v, %v",
			found, err)

		return
	}
	rec.PeerCommitSeen = true
	if err := lc.channelState.PutSpliceReserves(rec); err != nil {
		lc.log.Errorf("unable to record splice reserves: %v", err)

		return
	}
	lc.spliceLenientCSSaved = true
}

// endSpliceLenience ends the leniency for earlier reserves once we have
// signed a commitment after the peer's first commitment_signed since the
// change. Called with the channel's lock held.
func (lc *LightningChannel) endSpliceLenience() {
	if len(lc.spliceLenient) == 0 || !lc.spliceLenientCS ||
		lc.spliceSwitchConn {
		return
	}

	rec, found, err := lc.channelState.FetchSpliceReserves()
	if err != nil || !found {
		lc.log.Errorf("unable to read splice reserves: found=%v, %v",
			found, err)

		return
	}
	rec.Lenient = nil
	rec.PeerCommitSeen = false
	if err := lc.channelState.PutSpliceReserves(rec); err != nil {
		lc.log.Errorf("unable to record splice reserves: %v", err)

		return
	}

	lc.spliceLenient = nil
	lc.spliceLenientCS = false
	lc.spliceLenientCSSaved = false
	lc.log.Debugf("splice reserves: leniency for earlier reserves over")
}

// reserveLenience says how far validateCommitmentSanity may fall back on
// the splice reserves still owed leniency (spliceLenient).
type reserveLenience uint8

const (
	// lenientNone holds both sides to the current reserves.
	lenientNone reserveLenience = iota

	// lenientFull accepts a commitment an earlier set of reserves allows,
	// for what the peer sent.
	lenientFull

	// lenientTheirs holds our balance to the current reserve and the
	// peer's to an earlier one: for our own add, which can't lower the
	// peer's balance, on a view holding updates of the peer's taken under
	// the earlier reserves.
	lenientTheirs
)

// reservesAllow reports whether the balances keep the reserves given, by the
// rule validateCommitmentSanity applies: a balance that went down may not end
// below its side's reserve. Each side is reported apart.
func reservesAllow(ourBalance, ourInitial, theirBalance,
	theirInitial lnwire.MilliSatoshi, ourReserve,
	theirReserve btcutil.Amount) (bool, bool) {

	our := lnwire.NewMSatFromSatoshis(ourReserve)
	their := lnwire.NewMSatFromSatoshis(theirReserve)

	return !(ourBalance < ourInitial && ourBalance < our),
		!(theirBalance < theirInitial && theirBalance < their)
}

// spliceLenientAllows reports whether, failing the current reserves, the
// balances keep the reserves as mode allows: a whole set still owed
// leniency (lenientFull), or our side the current reserve and the peer's one
// still owed leniency (lenientTheirs).
func (lc *LightningChannel) spliceLenientAllows(mode reserveLenience,
	ourBalance, ourInitial, theirBalance,
	theirInitial lnwire.MilliSatoshi) bool {

	if mode == lenientNone {
		return false
	}
	ourOK, _ := reservesAllow(ourBalance, ourInitial, theirBalance,
		theirInitial, lc.channelState.LocalChanCfg.ChanReserve,
		lc.channelState.RemoteChanCfg.ChanReserve)
	sets := append(append([]channeldb.ReservePair(nil),
		lc.spliceLenient...), lc.spliceSubst...)
	for _, p := range sets {
		o, t := reservesAllow(ourBalance, ourInitial, theirBalance,
			theirInitial, p.Local, p.Remote)
		// The peer's balance held to the earlier set, ours to it or
		// to the current one: our own updates met the current one.
		if t && (ourOK || (mode == lenientFull && o)) {

			lc.log.Debugf("commitment accepted under the splice "+
				"reserves before the last change (%v/%v)",
				p.Local, p.Remote)

			return true
		}
	}

	return false
}

// receiveLenience is the leniency for what the peer sends: full until its
// first commitment_signed after the reserves changed, none after; full all
// through the connection that changed them, and the one whose peer named
// less than it had locked.
func (lc *LightningChannel) receiveLenience() reserveLenience {
	switch {
	case len(lc.spliceSubst) > 0:
		return lenientFull

	case len(lc.spliceLenient) > 0 &&
		(lc.spliceSwitchConn || !lc.spliceLenientCS):

		return lenientFull
	}

	return lenientNone
}

// signLenience is the leniency for the commitment we sign while the
// leniency lasts: it holds the peer's updates only as far as we have taken
// them in a commitment of ours, and those after its first commitment_signed
// since the change were held to the current reserves when that commitment
// came in, so the earlier reserves still cover the ones before.
func (lc *LightningChannel) signLenience() reserveLenience {
	if len(lc.spliceLenient) == 0 && len(lc.spliceSubst) == 0 {
		return lenientNone
	}

	return lenientFull
}

// addLenience is the leniency for an add of ours: our balance meets the
// current reserve, the peer's may still be held to an earlier one, its
// updates from before its commitment_signed being in the view.
func (lc *LightningChannel) addLenience() reserveLenience {
	if len(lc.spliceLenient) == 0 && len(lc.spliceSubst) == 0 {
		return lenientNone
	}

	return lenientTheirs
}

// reserveFloor is a set of reserves our own updates keep on this connection
// besides the current ones (LightningChannel.spliceFloor): on every funding,
// or on one splice's only.
type reserveFloor struct {
	funding       fn.Option[chainhash.Hash]
	local, remote btcutil.Amount

	// fromReestablish marks a floor ApplyReestablishReserves set, which a
	// later call replaces.
	fromReestablish bool
}

// floorReserves returns the highest of each side's floor on the funding
// given, or false if none applies.
func (lc *LightningChannel) floorReserves(
	funding chainhash.Hash) (btcutil.Amount, btcutil.Amount, bool) {

	var local, remote btcutil.Amount
	found := false
	for _, f := range lc.spliceFloor {
		if f.funding.IsSome() && f.funding.UnsafeFromSome() != funding {
			continue
		}
		local, remote = max(local, f.local), max(remote, f.remote)
		found = true
	}

	return local, remote, found
}

// floorAllows checks an add of ours against the floor on the funding given,
// from the balances after it. Our balance keeps our floor reserve. The
// peer's, which our add lowers only by the commitment fee and only when it
// is the opener, keeps its floor reserve then: if its own updates took it
// below that already, our add waits, which costs us an add and never the
// connection.
func (lc *LightningChannel) floorAllows(funding chainhash.Hash, ourBalance,
	ourInitial, theirBalance, theirInitial lnwire.MilliSatoshi) error {

	local, remote, ok := lc.floorReserves(funding)
	if !ok {
		return nil
	}
	ourOK, theirOK := reservesAllow(ourBalance, ourInitial, theirBalance,
		theirInitial, local, remote)
	switch {
	case !ourOK:
		return fmt.Errorf("%w: our balance below the reserve %v our "+
			"updates keep on this connection", ErrBelowChanReserve,
			local)

	case !theirOK && !lc.channelState.IsInitiator:
		return fmt.Errorf("%w: their balance below the reserve %v our "+
			"updates keep on this connection", ErrBelowChanReserve,
			remote)
	}

	return nil
}

// ApplyReestablishReserves takes the transactions both channel_reestablish
// messages name in my_current_funding_locked, ours and the peer's, before any
// update of this connection. The channel's reserves stay those applied as it
// loaded (ApplySpliceReserves); this adds what BOLT 2 asks for around them.
//
// The peer naming less than the lock it sent us (the funding transaction, an
// earlier splice, nothing, or a transaction we don't know: a node restored
// from a static backup, or one that lost its record in a crash) takes the
// reserves that transaction gives, and its updates on this connection are
// accepted under those (spliceSubst); ours meet the current reserves and,
// as a floor, those too, for a peer that applies reserves as it loads.
//
// Both naming a pending splice is a lock that completes now, which a peer
// switching at the exchange applies at once: our own updates also keep that
// splice's reserves on its funding on this connection (spliceFloor).
func (lc *LightningChannel) ApplyReestablishReserves(ours,
	theirs fn.Option[chainhash.Hash]) {

	lc.Lock()
	defer lc.Unlock()

	lc.spliceSubst = nil
	var floors []reserveFloor
	for _, f := range lc.spliceFloor {
		if !f.fromReestablish {
			floors = append(floors, f)
		}
	}
	lc.spliceFloor = floors

	isPending := func(txid chainhash.Hash) (*pendingFunding, bool) {
		for _, p := range lc.pendingFundings {
			if p.txid() == txid {
				return p, true
			}
		}

		return nil, false
	}

	// A lock completing at this exchange. Prototype (per-funding
	// reserves): no floor, the lock takes up the splice's reserve itself.
	if false && ours.IsSome() && theirs.IsSome() &&
		ours.UnsafeFromSome() == theirs.UnsafeFromSome() {

		txid := ours.UnsafeFromSome()
		if p, ok := isPending(txid); ok {
			r := lc.spliceReserveFor(p.Capacity)
			lc.spliceFloor = append(lc.spliceFloor, reserveFloor{
				funding: fn.Some(txid), local: r, remote: r,
				fromReestablish: true,
			})
			lc.log.Infof("splice reserves: the lock of %v completes "+
				"at this channel_reestablish; our updates keep its "+
				"reserves %v on it on this connection", txid, r)
		}
	}

	// Our lock is complete and the peer's last splice_locked is our
	// current funding, or a pending splice: naming either, or a splice
	// pending on it, leaves the reserves as they are.
	state := lc.channelState
	current := state.CurrentFundingOutpoint().Hash
	original := state.FundingOutpoint.Hash
	if current == original {
		return
	}
	named := theirs.UnwrapOr(original)
	if _, ok := isPending(named); ok || named == current {
		return
	}

	rec, found, err := state.FetchSpliceReserves()
	if err != nil || !found {
		lc.log.Errorf("unable to read splice reserves: found=%v, %v",
			found, err)

		return
	}
	local, remote := rec.OpeningLocal, rec.OpeningRemote
	if named != original {
		prevs, err := state.PreviousFundings()
		if err != nil {
			lc.log.Errorf("unable to read previous fundings: %v", err)
		}
		for _, p := range prevs {
			if p.OutPoint.Hash == named {
				r := lc.spliceReserveFor(p.Capacity)
				local, remote = r, r
			}
		}
	}
	if curLocal, curRemote := state.Reserves(); local == curLocal &&
		remote == curRemote {

		return
	}

	lc.spliceSubst = []channeldb.ReservePair{{Local: local, Remote: remote}}

	// The peer, having lost its record, may hold us to those reserves too
	// if it applies them as the channel loads: after a splice-out they are
	// the higher. Ours keep them as well on this connection, which costs
	// only an add of ours.
	lc.spliceFloor = append(lc.spliceFloor, reserveFloor{
		local: local, remote: remote, fromReestablish: true,
	})
	lc.log.Infof("splice reserves: the peer's channel_reestablish names "+
		"%v, not the funding it locked; on this connection its updates "+
		"are accepted under the reserves that gives, %v/%v, and ours "+
		"keep them too", named, local, remote)
}
