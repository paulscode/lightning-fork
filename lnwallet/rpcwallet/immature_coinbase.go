package rpcwallet

import (
	"github.com/btcsuite/btcd/btcutil"
	"github.com/lightningnetwork/lnd/lnwallet"
)

// ImmatureCoinbaseBalance forwards to the watch-only wallet, which holds the
// outputs; see btcwallet.BtcWallet.ImmatureCoinbaseBalance. The wallet
// controller is embedded as an interface, so the method would not otherwise
// be part of this type, and a node with a remote signer would report none.
func (r *RPCKeyRing) ImmatureCoinbaseBalance() (btcutil.Amount, error) {
	type reporter interface {
		ImmatureCoinbaseBalance() (btcutil.Amount, error)
	}

	w, ok := r.WalletController.(reporter)
	if !ok {
		return 0, nil
	}

	return w.ImmatureCoinbaseBalance()
}

// ImmatureCoinbaseOutputs forwards to the watch-only wallet, as
// ImmatureCoinbaseBalance does; see btcwallet.BtcWallet.ImmatureCoinbaseOutputs.
func (r *RPCKeyRing) ImmatureCoinbaseOutputs() ([]*lnwallet.Utxo, error) {
	type lister interface {
		ImmatureCoinbaseOutputs() ([]*lnwallet.Utxo, error)
	}

	w, ok := r.WalletController.(lister)
	if !ok {
		return nil, nil
	}

	return w.ImmatureCoinbaseOutputs()
}

// CoinbaseMaturity forwards to the watch-only wallet; see
// btcwallet.BtcWallet.CoinbaseMaturity.
func (r *RPCKeyRing) CoinbaseMaturity(height int32) int32 {
	type maturer interface {
		CoinbaseMaturity(height int32) int32
	}

	if w, ok := r.WalletController.(maturer); ok {
		return w.CoinbaseMaturity(height)
	}

	return r.netParams.RelayCoinbaseMaturityAt(height)
}
