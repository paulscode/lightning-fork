package offerserve

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/lightningnetwork/lnd/keychain"
)

// ErrNoBlindedSigner is returned when an offer that names no issuer id is to
// be made or answered on a node that cannot sign as one of its blinded nodes:
// one whose node key is held by a remote signer.
var ErrNoBlindedSigner = errors.New("signing as a blinded node needs the " +
	"node key on this node, not on a remote signer")

// BlindedSigner signs as the node's blinded node id on one of its own blinded
// paths. BOLT 12: an offer that carries offer_paths may leave
// offer_issuer_id out, and its invoices are then signed by the final
// blinded_node_id of the path the invoice request came over, which is the node
// key multiplied by that path's blinding factor at this node.
type BlindedSigner interface {
	// BlindedNodeID is the blinded node id of this node on the path whose
	// path key at this node is pathKey.
	BlindedNodeID(pathKey *btcec.PublicKey) (*btcec.PublicKey, error)

	// SignBlinded makes a BIP 340 signature with that blinded node id's
	// key over the tagged hash of msg, as a schnorr message signature
	// with a tag is made.
	SignBlinded(pathKey *btcec.PublicKey, msg,
		tag []byte) (*schnorr.Signature, error)
}

// keyRingBlindedSigner signs with the node key from the wallet's key ring.
type keyRingBlindedSigner struct {
	keyRing keychain.SecretKeyRing
	nodeKey keychain.KeyDescriptor
}

// NewKeyRingBlindedSigner returns a BlindedSigner using the node key from
// the key ring, or ErrNoBlindedSigner if the key ring cannot give it out, as
// with a remote signer.
func NewKeyRingBlindedSigner(keyRing keychain.SecretKeyRing,
	nodeKey keychain.KeyDescriptor) (BlindedSigner, error) {

	priv, err := keyRing.DerivePrivKey(nodeKey)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNoBlindedSigner, err)
	}
	if nodeKey.PubKey != nil && !priv.PubKey().IsEqual(nodeKey.PubKey) {
		return nil, errors.New("blinded signer: the key ring's node " +
			"key does not match")
	}

	return &keyRingBlindedSigner{keyRing: keyRing, nodeKey: nodeKey}, nil
}

// blindingFactor is HMAC256("blinded_node_id", ss) with ss = SHA256(n·E),
// the factor the path's builder multiplied the node id by at this hop
// (BOLT 4, route blinding).
func blindingFactor(priv *btcec.PrivateKey,
	pathKey *btcec.PublicKey) btcec.ModNScalar {

	var point, pk btcec.JacobianPoint
	pathKey.AsJacobian(&pk)
	btcec.ScalarMultNonConst(&priv.Key, &pk, &point)
	point.ToAffine()
	ss := sha256.Sum256(
		btcec.NewPublicKey(&point.X, &point.Y).SerializeCompressed(),
	)

	mac := hmac.New(sha256.New, []byte("blinded_node_id"))
	mac.Write(ss[:])
	var factor btcec.ModNScalar
	factor.SetByteSlice(mac.Sum(nil))

	return factor
}

// blindedPrivKey is the private key of this node's blinded node id on the
// path with the given path key: the node key times the blinding factor.
func (s *keyRingBlindedSigner) blindedPrivKey(
	pathKey *btcec.PublicKey) (*btcec.PrivateKey, error) {

	if pathKey == nil {
		return nil, errors.New("no path key: the request did not " +
			"come over a blinded path")
	}
	priv, err := s.keyRing.DerivePrivKey(s.nodeKey)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNoBlindedSigner, err)
	}
	factor := blindingFactor(priv, pathKey)
	var k btcec.ModNScalar
	k.Set(&priv.Key)
	k.Mul(&factor)
	if k.IsZero() {
		return nil, errors.New("blinded key is zero")
	}

	return &btcec.PrivateKey{Key: k}, nil
}

// BlindedNodeID implements BlindedSigner.
func (s *keyRingBlindedSigner) BlindedNodeID(
	pathKey *btcec.PublicKey) (*btcec.PublicKey, error) {

	priv, err := s.blindedPrivKey(pathKey)
	if err != nil {
		return nil, err
	}

	return priv.PubKey(), nil
}

// SignBlinded implements BlindedSigner.
func (s *keyRingBlindedSigner) SignBlinded(pathKey *btcec.PublicKey, msg,
	tag []byte) (*schnorr.Signature, error) {

	priv, err := s.blindedPrivKey(pathKey)
	if err != nil {
		return nil, err
	}
	digest := msg
	if len(tag) > 0 {
		h := chainhash.TaggedHash(tag, msg)
		digest = h[:]
	}

	return schnorr.Sign(priv, digest)
}
