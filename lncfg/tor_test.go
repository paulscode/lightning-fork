package lncfg

import (
	"testing"

	"github.com/lightningnetwork/lnd/tor"
	"github.com/stretchr/testify/require"
)

// TestTorDoS checks that the onion service DoS options are passed to the tor
// package unchanged, and that the zero value requests no defenses.
func TestTorDoS(t *testing.T) {
	t.Parallel()

	require.Equal(t, tor.DoSConfig{}, (&Tor{}).DoS())

	cfg := &Tor{
		PoW:                    true,
		PoWQueueRate:           100,
		PoWQueueBurst:          1000,
		MaxStreams:             200,
		MaxStreamsCloseCircuit: true,
	}
	require.Equal(t, tor.DoSConfig{
		PoW:                    true,
		PoWQueueRate:           100,
		PoWQueueBurst:          1000,
		MaxStreams:             200,
		MaxStreamsCloseCircuit: true,
	}, cfg.DoS())
}
