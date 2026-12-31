package lncfg

import "github.com/lightningnetwork/lnd/tor"

// Tor holds the configuration options for the daemon's connection to tor.
//
//nolint:ll
type Tor struct {
	Active                      bool   `long:"active" description:"Allow outbound and inbound connections to be routed through Tor"`
	SOCKS                       string `long:"socks" description:"The host:port that Tor's exposed SOCKS5 proxy is listening on"`
	DNS                         string `long:"dns" description:"The DNS server as host:port that Tor will use for SRV queries - NOTE must have TCP resolution enabled"`
	StreamIsolation             bool   `long:"streamisolation" description:"Enable Tor stream isolation by randomizing user credentials for each connection."`
	SkipProxyForClearNetTargets bool   `long:"skip-proxy-for-clearnet-targets" description:"Allow the node to establish direct connections to services not running behind Tor."`
	Control                     string `long:"control" description:"The host:port that Tor is listening on for Tor control connections"`
	TargetIPAddress             string `long:"targetipaddress" description:"IP address that Tor should use as the target of the hidden service"`
	Password                    string `long:"password" description:"The password used to arrive at the HashedControlPassword for the control port. If provided, the HASHEDPASSWORD authentication method will be used instead of the SAFECOOKIE one."`
	V3                          bool   `long:"v3" description:"Automatically set up a v3 onion service to listen for inbound connections"`
	PrivateKeyPath              string `long:"privatekeypath" description:"The path to the private key of the onion service being created"`
	EncryptKey                  bool   `long:"encryptkey" description:"Encrypts the Tor private key file on disk"`
	WatchtowerKeyPath           string `long:"watchtowerkeypath" description:"The path to the private key of the watchtower onion service being created"`
	PoW                         bool   `long:"pow" description:"Enable Tor's proof-of-work DoS defense on the onion services lnd creates (requires Tor 0.4.9.2 or later; on older versions the services are created without it)"`
	PoWQueueRate                uint32 `long:"powqueuerate" description:"Rate, in requests per second, at which Tor processes queued introduction requests when the PoW defense is enabled (0 = Tor's default)"`
	PoWQueueBurst               uint32 `long:"powqueueburst" description:"Maximum burst of queued introduction requests Tor processes when the PoW defense is enabled (0 = Tor's default)"`
	MaxStreams                  int    `long:"maxstreams" description:"Maximum number of streams per rendezvous circuit on the onion services lnd creates (0 = unlimited, max 65535)"`
	MaxStreamsCloseCircuit      bool   `long:"maxstreamsclosecircuit" description:"Close the rendezvous circuit, instead of only rejecting the stream, when tor.maxstreams is exceeded"`
}

// DoS returns the onion service DoS defenses selected in the config, in the
// form expected by the tor package.
func (t *Tor) DoS() tor.DoSConfig {
	return tor.DoSConfig{
		PoW:                    t.PoW,
		PoWQueueRate:           t.PoWQueueRate,
		PoWQueueBurst:          t.PoWQueueBurst,
		MaxStreams:             t.MaxStreams,
		MaxStreamsCloseCircuit: t.MaxStreamsCloseCircuit,
	}
}
