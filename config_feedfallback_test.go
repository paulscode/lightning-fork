//go:build bridgerpc
// +build bridgerpc

package lnd

import (
	"testing"

	"github.com/lightningnetwork/lnd/lnrpc/bridgerpc"

	"github.com/stretchr/testify/require"
)

// The rate feed's proxy is shown in debug info without its user and password,
// which a read-only macaroon can ask for and users paste into issues.
func TestConfigToFlatMapRedactsTheFeedProxy(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SubRPCServers = &subRPCServerConfigs{BridgeRPC: &bridgerpc.Config{}}
	cfg.SubRPCServers.BridgeRPC.FeedFallback = "socks5://me:secret@10.0.0.2:1080"
	result, _, err := configToFlatMap(cfg)
	require.NoError(t, err)
	require.Equal(t, "socks5://[redacted]@10.0.0.2:1080",
		result["bridgerpc.feedfallback"])

	cfg.SubRPCServers.BridgeRPC.FeedFallback = "direct"
	result, _, err = configToFlatMap(cfg)
	require.NoError(t, err)
	require.Equal(t, "direct", result["bridgerpc.feedfallback"])
}
