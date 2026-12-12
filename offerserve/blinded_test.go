package offerserve

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntest/mock"
	"github.com/stretchr/testify/require"
)

// TestBlindedSignerMatchesPath checks that the blinded node id the signer
// derives from the path key at this node is the final blinded_node_id the
// path's builder published, for a path with this node as its introduction
// and for one with a peer before it, and that a signature with it verifies
// against that id over the tagged hash.
func TestBlindedSignerMatchesPath(t *testing.T) {
	t.Parallel()

	node, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	peer, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	signer, err := NewKeyRingBlindedSigner(
		&mock.SecretKeyRing{RootKey: node},
		keychain.KeyDescriptor{PubKey: node.PubKey()},
	)
	require.NoError(t, err)

	for _, hops := range [][]*btcec.PublicKey{
		{node.PubKey()},
		{peer.PubKey(), node.PubKey()},
	} {
		session, err := btcec.NewPrivateKey()
		require.NoError(t, err)
		infos := make([]*sphinx.HopInfo, len(hops))
		for i, h := range hops {
			infos[i] = &sphinx.HopInfo{NodePub: h, PlainText: []byte{1}}
		}
		path, err := sphinx.BuildBlindedPath(session, infos)
		require.NoError(t, err)

		final := path.Path.BlindedHops[len(hops)-1].BlindedNodePub
		got, err := signer.BlindedNodeID(path.LastEphemeralKey)
		require.NoError(t, err)
		require.True(t, got.IsEqual(final), "hops %d", len(hops))
		require.False(t, got.IsEqual(node.PubKey()))

		msg := chainhash.HashB([]byte("invoice merkle root"))
		tag := []byte("lightninginvoicesignature")
		sig, err := signer.SignBlinded(path.LastEphemeralKey, msg, tag)
		require.NoError(t, err)
		digest := chainhash.TaggedHash(tag, msg)
		require.True(t, sig.Verify(digest[:], final))
		require.False(t, sig.Verify(digest[:], node.PubKey()))
	}

	_, err = signer.BlindedNodeID(nil)
	require.Error(t, err)
}

// failingKeyRing gives out no private keys, as a remote signer's key ring.
type failingKeyRing struct {
	*mock.SecretKeyRing
}

func (*failingKeyRing) DerivePrivKey(
	keychain.KeyDescriptor) (*btcec.PrivateKey, error) {

	return nil, errors.New("not supported with remote signing")
}

// TestBlindedSignerRemoteSigner checks that a key ring that cannot give out
// the node key yields ErrNoBlindedSigner.
func TestBlindedSignerRemoteSigner(t *testing.T) {
	t.Parallel()

	_, err := NewKeyRingBlindedSigner(
		&failingKeyRing{&mock.SecretKeyRing{}}, keychain.KeyDescriptor{},
	)
	require.ErrorIs(t, err, ErrNoBlindedSigner)
}
