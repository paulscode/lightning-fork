package btcwallet

import (
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	base "github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightningnetwork/lnd/lnwallet"
)

// coinbaseMaturity returns the depth a coinbase output mined at height must
// reach before a spend of it will relay, and so before the wallet offers it.
//
// On the Bitcoin BLAKE2b chain that depends on where the coinbase was mined:
// under Bitcoin Knots 29.4.3, 6480 blocks for one mined before 979919 and
// 25920 for one from it, while consensus still allows many of them sooner.
// btcwallet asks the same question per coinbase (the fork in go.mod, wallet/
// coinbase_maturity.go there); upstream reads one CoinbaseMaturity for all of
// them, which cannot express this. Never less than CoinbaseMaturity.
func coinbaseMaturity(params *chaincfg.Params, height int32) int32 {
	maturity := params.RelayCoinbaseMaturityAt(height)
	if base := int32(params.CoinbaseMaturity); base > maturity {
		maturity = base
	}

	return maturity
}

// btcwallet must decide coinbase maturity itself (Wallet.CoinbaseMaturity,
// which knows where the long maturity ended): lnd reaches it through interface
// checks that would otherwise fall back to the fixed rule without a word if
// go.mod pinned a btcwallet without it.
var _ interface{ CoinbaseMaturity(int32) int32 } = (*base.Wallet)(nil)

// coinbaseMaturityOf returns the depth function the wallet w decides with:
// its own, which knows where the long maturity ended once the chain is past
// the RDTS expiry, or the fixed rule for a wallet without one, which never
// answers shallower.
func coinbaseMaturityOf(w interface{},
	params *chaincfg.Params) func(height int32) int32 {

	if m, ok := w.(interface{ CoinbaseMaturity(int32) int32 }); ok {
		return m.CoinbaseMaturity
	}

	return func(height int32) int32 {
		return coinbaseMaturity(params, height)
	}
}

// CoinbaseMaturity returns how deep a coinbase mined at height must be before
// the wallet spends it, as the wallet itself decides: the funding manager asks
// it for a channel whose funding output is a coinbase.
func (b *BtcWallet) CoinbaseMaturity(height int32) int32 {
	return coinbaseMaturityOf(b.wallet, b.netParams)(height)
}

// wtxmgrNamespace is the bucket btcwallet keeps its transaction store under.
// btcwallet does not export it; it has not changed since the store existed.
var wtxmgrNamespace = []byte("wtxmgr")

// ImmatureCoinbaseBalance returns the value of the coinbase outputs this
// wallet holds that are not yet deep enough for a spend of them to relay.
//
// btcwallet counts them in no spendable balance until they reach that depth
// (coinbaseMaturity), so without this a miner paid directly in coinbase
// outputs would see nothing of them for the length of the long maturity.
func (b *BtcWallet) ImmatureCoinbaseBalance() (btcutil.Amount, error) {
	outputs, err := b.ImmatureCoinbaseOutputs()
	if err != nil {
		return 0, err
	}

	var immature btcutil.Amount
	for _, output := range outputs {
		immature += output.Value
	}

	return immature, nil
}

// ImmatureCoinbaseOutputs returns the coinbase outputs this wallet holds that
// are not yet deep enough for a spend of them to relay, each with the first
// block a spend of it can be mined in. The wallet's coin selection never
// offers them, and ListUnspentWitness leaves them out, so this is the only
// place they can be seen one by one. It is one pass over the unspent outputs,
// which are all the wallet's own.
func (b *BtcWallet) ImmatureCoinbaseOutputs() ([]*lnwallet.Utxo, error) {
	w, ok := b.wallet.(*base.Wallet)
	if !ok {
		return nil, nil
	}

	maturity := coinbaseMaturityOf(w, w.ChainParams())
	tip := w.SyncedTo().Height

	var immature []*lnwallet.Utxo
	err := walletdb.View(w.Database(), func(tx walletdb.ReadTx) error {
		ns := tx.ReadBucket(wtxmgrNamespace)
		if ns == nil {
			return nil
		}

		unspent, err := w.TxStore.UnspentOutputs(ns)
		if err != nil {
			return err
		}

		for _, output := range unspent {
			if !output.FromCoinBase || output.Height <= 0 {
				continue
			}
			spendable := output.Height + maturity(output.Height)

			// The wallet offers an output once tip-height+1 reaches
			// the maturity, so one whose spend could go in the
			// next block is mature.
			if tip+1 >= spendable {
				continue
			}

			immature = append(immature, &lnwallet.Utxo{
				AddressType:      witnessAddressType(output.PkScript),
				Value:            output.Amount,
				Confirmations:    int64(tip - output.Height + 1),
				PkScript:         output.PkScript,
				OutPoint:         output.OutPoint,
				ImmatureCoinbase: true,
				SpendableHeight:  spendable,
			})
		}

		return nil
	})

	return immature, err
}

// witnessAddressType is the address type ListUnspentWitness gives an output
// with this script.
func witnessAddressType(pkScript []byte) lnwallet.AddressType {
	switch {
	case txscript.IsPayToWitnessPubKeyHash(pkScript):
		return lnwallet.WitnessPubKey

	// As in ListUnspentWitness: p2sh outputs the wallet holds are nested
	// p2wkh.
	case txscript.IsPayToScriptHash(pkScript):
		return lnwallet.NestedWitnessPubKey

	case txscript.IsPayToTaproot(pkScript):
		return lnwallet.TaprootPubkey

	default:
		return lnwallet.UnknownAddressType
	}
}
