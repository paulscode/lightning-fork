package btcwallet

import (
	"bytes"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcwallet/waddrmgr"
	base "github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/stretchr/testify/require"
)

// TestLoaderWalletsUseRelayMaturity checks the hook the design rests on: a
// wallet opened through NewWalletLoader holds each coinbase for the relay
// depth its own height calls for, in btcwallet's balances (the btcwallet fork
// in go.mod) and in ImmatureCoinbaseBalance. On mainnet a coinbase mined
// before 979919 is spendable 6480 deep, and one from 979919 only 25920 deep.
func TestLoaderWalletsUseRelayMaturity(t *testing.T) {
	t.Parallel()

	params := &chaincfg.MainNetParams

	loader, err := NewWalletLoader(
		params, 0, LoaderWithLocalWalletDB(t.TempDir(), false,
			time.Minute),
	)
	require.NoError(t, err)

	seed := make([]byte, 32)
	seed[0] = 1
	w, err := loader.CreateNewWallet(
		[]byte("public"), []byte("private"), seed, time.Now(),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = loader.UnloadWallet() })

	require.Equal(t, params.CoinbaseMaturity, w.ChainParams().CoinbaseMaturity,
		"the wallet's params were changed")

	// A wallet address, derived without the chain backend NewAddress
	// needs to watch it.
	scoped, err := w.Manager.FetchScopedKeyManager(waddrmgr.KeyScopeBIP0084)
	require.NoError(t, err)
	var pkScript []byte
	err = walletdb.Update(w.Database(), func(tx walletdb.ReadWriteTx) error {
		ns := tx.ReadWriteBucket([]byte("waddrmgr"))
		addrs, err := scoped.NextExternalAddresses(ns, 0, 1)
		if err != nil {
			return err
		}
		pkScript, err = txscript.PayToAddrScript(addrs[0].Address())

		return err
	})
	require.NoError(t, err)

	b := &BtcWallet{wallet: w}

	syncTo := func(height int32) {
		t.Helper()
		err := walletdb.Update(w.Database(), func(
			tx walletdb.ReadWriteTx) error {

			ns := tx.ReadWriteBucket([]byte("waddrmgr"))

			return w.Manager.SetSyncedTo(ns, &waddrmgr.BlockStamp{
				Height:    height,
				Hash:      chainhash.Hash{byte(height), 2},
				Timestamp: time.Now(),
			})
		})
		require.NoError(t, err)
	}

	// addCoinbase records a coinbase paying amount to the wallet, mined at
	// height.
	addCoinbase := func(height int32, amount int64) {
		t.Helper()

		coinbase := wire.NewMsgTx(1)
		coinbase.AddTxIn(&wire.TxIn{
			PreviousOutPoint: wire.OutPoint{
				Index: wire.MaxPrevOutIndex,
			},
			SignatureScript: []byte{0x01, byte(height)},
		})
		coinbase.AddTxOut(wire.NewTxOut(amount, pkScript))

		rec, err := wtxmgr.NewTxRecordFromMsgTx(coinbase, time.Now())
		require.NoError(t, err)
		block := &wtxmgr.BlockMeta{
			Block: wtxmgr.Block{
				Height: height,
				Hash:   chainhash.Hash{byte(height), 1},
			},
			Time: time.Now(),
		}

		err = walletdb.Update(w.Database(), func(
			tx walletdb.ReadWriteTx) error {

			ns := tx.ReadWriteBucket(wtxmgrNamespace)
			if err := w.TxStore.InsertTx(ns, rec, block); err != nil {
				return err
			}

			return w.TxStore.AddCredit(ns, rec, block, 0, false)
		})
		require.NoError(t, err)
	}

	const (
		before  = 979000 // long rule: 6480
		rolling = 979919 // rolling rule: 25920
	)
	addCoinbase(before, 1_000_000)
	addCoinbase(rolling, 2_000_000)

	minedAt := map[int64]int32{1_000_000: before, 2_000_000: rolling}

	// The first block a spend of each can be mined in.
	spendableAt := map[int64]int32{
		1_000_000: before + 6480,
		2_000_000: rolling + 25920,
	}

	check := func(tip int32, wantImmature btcutil.Amount) {
		t.Helper()
		syncTo(tip)

		immature, err := b.ImmatureCoinbaseBalance()
		require.NoError(t, err)
		require.Equal(t, wantImmature, immature, "at %d", tip)

		// The same coins one by one, each with where it unlocks.
		outputs, err := b.ImmatureCoinbaseOutputs()
		require.NoError(t, err)
		var listed btcutil.Amount
		for _, o := range outputs {
			listed += o.Value
			require.True(t, o.ImmatureCoinbase)
			require.Equal(t, lnwallet.WitnessPubKey, o.AddressType)
			require.Equal(t, spendableAt[int64(o.Value)],
				o.SpendableHeight, "at %d", tip)
			require.Less(t, tip+1, o.SpendableHeight)
			require.EqualValues(t, tip-minedAt[int64(o.Value)]+1,
				o.Confirmations)
		}
		require.Equal(t, wantImmature, listed, "listed at %d", tip)

		bals, err := w.CalculateAccountBalances(0, 1)
		require.NoError(t, err)
		require.Equal(t, wantImmature, bals.ImmatureReward,
			"btcwallet at %d", tip)
		require.Equal(t, 3_000_000-wantImmature, bals.Spendable,
			"btcwallet at %d", tip)
	}

	// Past consensus for both, short of relay for both.
	check(rolling+150, 3_000_000)

	// One block short of it, both are held: a spend couldn't go in the
	// next block yet.
	check(before+6480-2, 3_000_000)

	// The earlier coinbase reaches 6480; the later one is held.
	check(before+6480-1, 2_000_000)

	// 6480 deep is not enough for a coinbase from 979919.
	check(rolling+6480-1, 2_000_000)

	// Held one block short of 25920, mature at it.
	check(rolling+25920-2, 2_000_000)
	check(rolling+25920-1, 0)
}

// TestMinedCoinbaseDetails checks that the transaction list marks a coinbase
// and says from which block it can be spent, the depth its own height calls
// for, and leaves an ordinary transaction unmarked.
func TestMinedCoinbaseDetails(t *testing.T) {
	t.Parallel()

	params := &chaincfg.MainNetParams
	pkScript := append([]byte{txscript.OP_0, txscript.OP_DATA_20},
		make([]byte, 20)...)

	serialize := func(tx *wire.MsgTx) []byte {
		var buf bytes.Buffer
		require.NoError(t, tx.Serialize(&buf))
		return buf.Bytes()
	}

	coinbase := wire.NewMsgTx(1)
	coinbase.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Index: wire.MaxPrevOutIndex},
		SignatureScript:  []byte{0x01, 0x02},
	})
	coinbase.AddTxOut(wire.NewTxOut(1_000_000, pkScript))

	ordinary := wire.NewMsgTx(2)
	ordinary.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Hash: chainhash.Hash{7}},
	})
	ordinary.AddTxOut(wire.NewTxOut(500_000, pkScript))

	summary := func(tx *wire.MsgTx) base.TransactionSummary {
		hash := tx.TxHash()
		return base.TransactionSummary{
			Hash:        &hash,
			Transaction: serialize(tx),
			MyOutputs: []base.TransactionSummaryOutput{
				{Index: 0},
			},
		}
	}

	for _, tc := range []struct {
		height        int32
		wantSpendable int32
	}{
		// Mined before 979919: 6480 deep.
		{height: 979000, wantSpendable: 979000 + 6480},
		// From 979919: 25920 deep.
		{height: 979919, wantSpendable: 979919 + 25920},
	} {
		block := base.Block{
			Hash:   &chainhash.Hash{1},
			Height: tc.height,
			Transactions: []base.TransactionSummary{
				summary(coinbase), summary(ordinary),
			},
		}
		details, err := minedTransactionsToDetails(
			tc.height+10, block, params,
			coinbaseMaturityOf(nil, params),
		)
		require.NoError(t, err)
		require.Len(t, details, 2)

		require.True(t, details[0].Coinbase)
		require.Equal(t, tc.wantSpendable, details[0].SpendableHeight)
		require.EqualValues(t, 1_000_000, details[0].Value)

		require.False(t, details[1].Coinbase)
		require.Zero(t, details[1].SpendableHeight)
	}
}

// fixedMaturity is a wallet that knows its own coinbase maturity.
type fixedMaturity int32

func (f fixedMaturity) CoinbaseMaturity(int32) int32 { return int32(f) }

// TestCoinbaseMaturityOf checks that lnd asks the wallet for the depth when
// the wallet has its own answer (btcwallet's, which knows where the long
// maturity ended), and falls back to the chain parameters otherwise.
func TestCoinbaseMaturityOf(t *testing.T) {
	t.Parallel()

	params := &chaincfg.MainNetParams
	require.EqualValues(t, 100, coinbaseMaturityOf(
		fixedMaturity(100), params,
	)(979919))
	require.EqualValues(t, 25920, coinbaseMaturityOf(nil, params)(979919))
	require.EqualValues(t, 6480, coinbaseMaturityOf(nil, params)(979000))
}
