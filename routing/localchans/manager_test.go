package localchans

import (
	"context"
	"encoding/hex"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/discovery"
	"github.com/lightningnetwork/lnd/funding"
	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/routing"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/stretchr/testify/require"
)

// TestManager tests that the local channel manager properly propagates fee
// updates to gossiper and links.
func TestManager(t *testing.T) {
	t.Parallel()

	type channel struct {
		edgeInfo *models.ChannelEdgeInfo
	}

	var (
		chanPointValid     = wire.OutPoint{Hash: chainhash.Hash{1}, Index: 2}
		chanCap            = btcutil.Amount(1000)
		chanPointMissing   = wire.OutPoint{Hash: chainhash.Hash{2}, Index: 2}
		maxPendingAmount   = lnwire.MilliSatoshi(999000)
		minHTLC            = lnwire.MilliSatoshi(2000)
		expectedNumUpdates int
		channelSet         []channel
	)

	sp := [33]byte{}
	_, _ = hex.Decode(sp[:], []byte("028d7500dd4c12685d1f568b4c2b5048e85"+
		"34b873319f3a8daa612b469132ec7f7"))
	rp := [33]byte{}
	_, _ = hex.Decode(rp[:], []byte("034f355bdcb7cc0af728ef3cceb9615d906"+
		"84bb5b2ca5f859ab0f0b704075871aa"))
	selfpub, _ := btcec.ParsePubKey(sp[:])
	remotepub, _ := btcec.ParsePubKey(rp[:])
	localMultisigPrivKey, _ := btcec.NewPrivateKey()
	localMultisigKey := localMultisigPrivKey.PubKey()
	remoteMultisigPrivKey, _ := btcec.NewPrivateKey()
	remoteMultisigKey := remoteMultisigPrivKey.PubKey()
	newPolicy := routing.ChannelPolicy{
		FeeSchema: routing.FeeSchema{
			BaseFee: 100,
			FeeRate: 200,
		},
		TimeLockDelta: 80,
		MaxHTLC:       5000,
	}

	currentPolicy := models.ChannelEdgePolicy{
		Version:      lnwire.GossipVersion1,
		MinHTLC:      minHTLC,
		MessageFlags: lnwire.ChanUpdateRequiredMaxHtlc,
	}

	updateForwardingPolicies := func(
		chanPolicies map[wire.OutPoint]models.ForwardingPolicy) {

		if len(chanPolicies) == 0 {
			return
		}

		if len(chanPolicies) != 1 {
			t.Fatal("unexpected number of policies to apply")
		}

		policy := chanPolicies[chanPointValid]
		if policy.TimeLockDelta != newPolicy.TimeLockDelta {
			t.Fatal("unexpected time lock delta")
		}
		if policy.BaseFee != newPolicy.BaseFee {
			t.Fatal("unexpected base fee")
		}
		if uint32(policy.FeeRate) != newPolicy.FeeRate {
			t.Fatal("unexpected base fee")
		}
		if policy.MaxHTLC != newPolicy.MaxHTLC {
			t.Fatal("unexpected max htlc")
		}
	}

	propagateChanPolicyUpdate := func(
		edgesToUpdate []discovery.EdgeWithInfo) error {

		if len(edgesToUpdate) != expectedNumUpdates {
			t.Fatalf("unexpected number of updates,"+
				" expected %d got %d", expectedNumUpdates,
				len(edgesToUpdate))
		}

		for _, edge := range edgesToUpdate {
			policy := edge.Edge
			if !policy.MessageFlags.HasMaxHtlc() {
				t.Fatal("expected max htlc flag")
			}
			if policy.TimeLockDelta != uint16(newPolicy.TimeLockDelta) {
				t.Fatal("unexpected time lock delta")
			}
			if policy.FeeBaseMSat != newPolicy.BaseFee {
				t.Fatal("unexpected base fee")
			}
			if uint32(policy.FeeProportionalMillionths) != newPolicy.FeeRate {
				t.Fatal("unexpected base fee")
			}
			if policy.MaxHTLC != newPolicy.MaxHTLC {
				t.Fatal("unexpected max htlc")
			}
		}

		return nil
	}

	forAllOutgoingChannels := func(_ context.Context,
		cb func(*models.ChannelEdgeInfo,
			*models.ChannelEdgePolicy) error, _ func()) error {

		for _, c := range channelSet {
			if err := cb(c.edgeInfo, &currentPolicy); err != nil {
				return err
			}
		}
		return nil
	}

	fetchChannel := func(chanPoint wire.OutPoint) (*channeldb.OpenChannel,
		error) {

		if chanPoint == chanPointMissing {
			return &channeldb.OpenChannel{}, channeldb.ErrChannelNotFound
		}

		bounds := channeldb.ChannelStateBounds{
			MaxPendingAmount: maxPendingAmount,
			MinHTLC:          minHTLC,
		}

		return &channeldb.OpenChannel{
			FundingOutpoint: chanPointValid,
			IdentityPub:     remotepub,
			LocalChanCfg: channeldb.ChannelConfig{
				ChannelStateBounds: bounds,
				MultiSigKey: keychain.KeyDescriptor{
					PubKey: localMultisigKey,
				},
			},
			RemoteChanCfg: channeldb.ChannelConfig{
				ChannelStateBounds: bounds,
				MultiSigKey: keychain.KeyDescriptor{
					PubKey: remoteMultisigKey,
				},
			},
		}, nil
	}

	addEdge := func(_ context.Context, _ *models.ChannelEdgeInfo) error {
		return nil
	}

	manager := Manager{
		UpdateForwardingPolicies:  updateForwardingPolicies,
		PropagateChanPolicyUpdate: propagateChanPolicyUpdate,
		ForAllOutgoingChannels:    forAllOutgoingChannels,
		FetchChannel:              fetchChannel,
		SelfPub:                   selfpub,
		DefaultRoutingPolicy: models.ForwardingPolicy{
			MinHTLCOut:    minHTLC,
			MaxHTLC:       maxPendingAmount,
			BaseFee:       lnwire.MilliSatoshi(1000),
			FeeRate:       lnwire.MilliSatoshi(0),
			InboundFee:    models.InboundFee{},
			TimeLockDelta: 80,
		},
		AddEdge: addEdge,
	}

	// Policy with no max htlc value.
	MaxHTLCPolicy := currentPolicy
	MaxHTLCPolicy.MaxHTLC = newPolicy.MaxHTLC
	noMaxHtlcPolicy := newPolicy
	noMaxHtlcPolicy.MaxHTLC = 0

	tests := []struct {
		name                   string
		currentPolicy          models.ChannelEdgePolicy
		newPolicy              routing.ChannelPolicy
		channelSet             []channel
		specifiedChanPoints    []wire.OutPoint
		createMissingEdge      bool
		expectedNumUpdates     int
		expectedUpdateFailures []lnrpc.UpdateFailure
		expectErr              error
	}{
		{
			name:          "valid channel",
			currentPolicy: currentPolicy,
			newPolicy:     newPolicy,
			channelSet: []channel{
				{
					//nolint:ll
					edgeInfo: func() *models.ChannelEdgeInfo {
						info, err := models.NewV1Channel(
							0,
							chainhash.Hash{},
							route.Vertex{},
							route.Vertex{},
							&models.ChannelV1Fields{},
							models.WithCapacity(chanCap),
							models.WithChannelPoint(chanPointValid),
						)
						require.NoError(t, err)

						return info
					}(),
				},
			},
			specifiedChanPoints:    []wire.OutPoint{chanPointValid},
			createMissingEdge:      false,
			expectedNumUpdates:     1,
			expectedUpdateFailures: []lnrpc.UpdateFailure{},
			expectErr:              nil,
		},
		{
			name:          "all channels",
			currentPolicy: currentPolicy,
			newPolicy:     newPolicy,
			channelSet: []channel{
				{
					//nolint:ll
					edgeInfo: func() *models.ChannelEdgeInfo {
						info, err := models.NewV1Channel(
							0,
							chainhash.Hash{},
							route.Vertex{},
							route.Vertex{},
							&models.ChannelV1Fields{},
							models.WithCapacity(chanCap),
							models.WithChannelPoint(chanPointValid),
						)
						require.NoError(t, err)

						return info
					}(),
				},
			},
			specifiedChanPoints:    []wire.OutPoint{},
			createMissingEdge:      false,
			expectedNumUpdates:     1,
			expectedUpdateFailures: []lnrpc.UpdateFailure{},
			expectErr:              nil,
		},
		{
			name:          "missing channel",
			currentPolicy: currentPolicy,
			newPolicy:     newPolicy,
			channelSet: []channel{
				{
					//nolint:ll
					edgeInfo: func() *models.ChannelEdgeInfo {
						info, err := models.NewV1Channel(
							0,
							chainhash.Hash{},
							route.Vertex{},
							route.Vertex{},
							&models.ChannelV1Fields{},
							models.WithCapacity(chanCap),
							models.WithChannelPoint(chanPointValid),
						)

						require.NoError(t, err)

						return info
					}(),
				},
			},
			specifiedChanPoints: []wire.OutPoint{chanPointMissing},
			createMissingEdge:   false,
			expectedNumUpdates:  0,
			expectedUpdateFailures: []lnrpc.UpdateFailure{
				lnrpc.UpdateFailure_UPDATE_FAILURE_NOT_FOUND,
			},
			expectErr: nil,
		},
		{
			// Here, no max htlc is specified, the max htlc value
			// should be kept unchanged.
			name:          "no max htlc specified",
			currentPolicy: MaxHTLCPolicy,
			newPolicy:     noMaxHtlcPolicy,
			channelSet: []channel{
				{
					//nolint:ll
					edgeInfo: func() *models.ChannelEdgeInfo {
						info, err := models.NewV1Channel(
							0,
							chainhash.Hash{},
							route.Vertex{},
							route.Vertex{},
							&models.ChannelV1Fields{},
							models.WithCapacity(chanCap),
							models.WithChannelPoint(chanPointValid),
						)

						require.NoError(t, err)

						return info
					}(),
				},
			},
			specifiedChanPoints:    []wire.OutPoint{chanPointValid},
			createMissingEdge:      false,
			expectedNumUpdates:     1,
			expectedUpdateFailures: []lnrpc.UpdateFailure{},
			expectErr:              nil,
		},
		{
			// Here, the edge is missing, causing the edge to be
			// recreated.
			name:                   "missing edge recreated",
			currentPolicy:          models.ChannelEdgePolicy{},
			newPolicy:              newPolicy,
			channelSet:             []channel{},
			specifiedChanPoints:    []wire.OutPoint{chanPointValid},
			createMissingEdge:      true,
			expectedNumUpdates:     1,
			expectedUpdateFailures: []lnrpc.UpdateFailure{},
			expectErr:              nil,
		},
		{
			// Here, the edge is missing, but the edge will not be
			// recreated, because createMissingEdge is false.
			name:                "missing edge ignored",
			currentPolicy:       models.ChannelEdgePolicy{},
			newPolicy:           newPolicy,
			channelSet:          []channel{},
			specifiedChanPoints: []wire.OutPoint{chanPointValid},
			createMissingEdge:   false,
			expectedNumUpdates:  0,
			expectedUpdateFailures: []lnrpc.UpdateFailure{
				lnrpc.UpdateFailure_UPDATE_FAILURE_UNKNOWN,
			},
			expectErr: nil,
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			currentPolicy = test.currentPolicy
			channelSet = test.channelSet
			expectedNumUpdates = test.expectedNumUpdates

			failedUpdates, err := manager.UpdatePolicy(
				t.Context(),
				test.newPolicy,
				test.createMissingEdge,
				test.specifiedChanPoints...)

			if len(failedUpdates) != len(test.expectedUpdateFailures) {
				t.Fatalf("wrong number of failed policy updates")
			}

			if len(test.expectedUpdateFailures) > 0 {
				if failedUpdates[0].Reason != test.expectedUpdateFailures[0] {
					t.Fatalf("wrong expected policy update failure")
				}
			}

			require.Equal(t, test.expectErr, err)
		})
	}
}

// Tests creating a new edge in the manager where the local pubkey is the
// lexicographically lesser or the two.
func TestCreateEdgeLower(t *testing.T) {
	sp := [33]byte{}
	_, _ = hex.Decode(sp[:], []byte("028d7500dd4c12685d1f568b4c2b5048e85"+
		"34b873319f3a8daa612b469132ec7f7"))
	rp := [33]byte{}
	_, _ = hex.Decode(rp[:], []byte("034f355bdcb7cc0af728ef3cceb9615d906"+
		"84bb5b2ca5f859ab0f0b704075871aa"))
	selfpub, _ := btcec.ParsePubKey(sp[:])
	remotepub, _ := btcec.ParsePubKey(rp[:])
	localMultisigPrivKey, _ := btcec.NewPrivateKey()
	localMultisigKey := localMultisigPrivKey.PubKey()
	remoteMultisigPrivKey, _ := btcec.NewPrivateKey()
	remoteMultisigKey := remoteMultisigPrivKey.PubKey()
	timestamp := time.Now()
	defaultPolicy := models.ForwardingPolicy{
		MinHTLCOut: 1,
		MaxHTLC:    2,
		BaseFee:    3,
		FeeRate:    4,
		InboundFee: models.InboundFee{
			Base: 5,
			Rate: 6,
		},
		TimeLockDelta: 7,
	}

	channel := &channeldb.OpenChannel{
		IdentityPub: remotepub,
		LocalChanCfg: channeldb.ChannelConfig{
			MultiSigKey: keychain.KeyDescriptor{
				PubKey: localMultisigKey,
			},
		},
		RemoteChanCfg: channeldb.ChannelConfig{
			MultiSigKey: keychain.KeyDescriptor{
				PubKey: remoteMultisigKey,
			},
		},
		ShortChannelID: lnwire.NewShortChanIDFromInt(8),
		ChainHash:      *chaincfg.RegressionNetParams.GenesisHash,
		Capacity:       9,
		FundingOutpoint: wire.OutPoint{
			Hash:  chainhash.Hash([32]byte{}),
			Index: 0,
		},
	}

	fundingScript, err := funding.MakeFundingScript(channel)
	require.NoError(t, err)

	btcKey1 := route.NewVertex(localMultisigKey)
	btcKey2 := route.NewVertex(remoteMultisigKey)
	expectedInfo, err := models.NewV1Channel(
		8, channel.ChainHash, sp, rp, &models.ChannelV1Fields{
			BitcoinKey1Bytes: btcKey1,
			BitcoinKey2Bytes: btcKey2,
		},
		models.WithCapacity(9),
		models.WithChannelPoint(channel.FundingOutpoint),
		models.WithFundingScript(fundingScript),
	)
	require.NoError(t, err)

	expectedEdge := &models.ChannelEdgePolicy{
		Version:                   lnwire.GossipVersion1,
		ChannelID:                 8,
		LastUpdate:                timestamp,
		TimeLockDelta:             7,
		ChannelFlags:              0,
		MessageFlags:              lnwire.ChanUpdateRequiredMaxHtlc,
		FeeBaseMSat:               3,
		FeeProportionalMillionths: 4,
		MinHTLC:                   1,
		MaxHTLC:                   2,
		SigBytes:                  nil,
		ToNode:                    rp,
		ExtraOpaqueData:           nil,
	}
	manager := Manager{
		SelfPub:              selfpub,
		DefaultRoutingPolicy: defaultPolicy,
	}

	info, edge, err := manager.createEdge(channel, timestamp)
	require.NoError(t, err)
	require.Equal(t, expectedInfo, info)
	require.Equal(t, expectedEdge, edge)
}

// Tests creating a new edge in the manager where the local pubkey is the
// lexicographically higher or the two.
func TestCreateEdgeHigher(t *testing.T) {
	sp := [33]byte{}
	_, _ = hex.Decode(sp[:], []byte("034f355bdcb7cc0af728ef3cceb9615d906"+
		"84bb5b2ca5f859ab0f0b704075871aa"))
	rp := [33]byte{}
	_, _ = hex.Decode(rp[:], []byte("028d7500dd4c12685d1f568b4c2b5048e85"+
		"34b873319f3a8daa612b469132ec7f7"))
	selfpub, _ := btcec.ParsePubKey(sp[:])
	remotepub, _ := btcec.ParsePubKey(rp[:])
	localMultisigPrivKey, _ := btcec.NewPrivateKey()
	localMultisigKey := localMultisigPrivKey.PubKey()
	remoteMultisigPrivKey, _ := btcec.NewPrivateKey()
	remoteMultisigKey := remoteMultisigPrivKey.PubKey()
	timestamp := time.Now()
	defaultPolicy := models.ForwardingPolicy{
		MinHTLCOut: 1,
		MaxHTLC:    2,
		BaseFee:    3,
		FeeRate:    4,
		InboundFee: models.InboundFee{
			Base: 5,
			Rate: 6,
		},
		TimeLockDelta: 7,
	}

	channel := &channeldb.OpenChannel{
		IdentityPub: remotepub,
		LocalChanCfg: channeldb.ChannelConfig{
			MultiSigKey: keychain.KeyDescriptor{
				PubKey: localMultisigKey,
			},
		},
		RemoteChanCfg: channeldb.ChannelConfig{
			MultiSigKey: keychain.KeyDescriptor{
				PubKey: remoteMultisigKey,
			},
		},
		ShortChannelID: lnwire.NewShortChanIDFromInt(8),
		ChainHash:      *chaincfg.RegressionNetParams.GenesisHash,
		Capacity:       9,
		FundingOutpoint: wire.OutPoint{
			Hash:  chainhash.Hash([32]byte{}),
			Index: 0,
		},
	}

	fundingScript, err := funding.MakeFundingScript(channel)
	require.NoError(t, err)

	btcKey1 := route.NewVertex(remoteMultisigKey)
	btcKey2 := route.NewVertex(localMultisigKey)
	expectedInfo, err := models.NewV1Channel(
		8, channel.ChainHash, rp, sp,
		&models.ChannelV1Fields{
			BitcoinKey1Bytes: btcKey1,
			BitcoinKey2Bytes: btcKey2,
		},
		models.WithCapacity(9),
		models.WithChannelPoint(channel.FundingOutpoint),
		models.WithFundingScript(fundingScript),
	)
	require.NoError(t, err)

	expectedEdge := &models.ChannelEdgePolicy{
		Version:                   lnwire.GossipVersion1,
		ChannelID:                 8,
		LastUpdate:                timestamp,
		TimeLockDelta:             7,
		ChannelFlags:              1,
		MessageFlags:              lnwire.ChanUpdateRequiredMaxHtlc,
		FeeBaseMSat:               3,
		FeeProportionalMillionths: 4,
		MinHTLC:                   1,
		MaxHTLC:                   2,
		SigBytes:                  nil,
		ToNode:                    rp,
		ExtraOpaqueData:           nil,
	}
	manager := Manager{
		SelfPub:              selfpub,
		DefaultRoutingPolicy: defaultPolicy,
	}

	info, edge, err := manager.createEdge(channel, timestamp)
	require.NoError(t, err)
	require.Equal(t, expectedInfo, info)
	require.Equal(t, expectedEdge, edge)
}

// TestFollowMaxHTLC checks the channel_update after a splice raised the max
// in-flight value our HTLCs are held to: a policy limited to the earlier value
// rises to the new one, within the channel's capacity, keeping its fees; one
// the operator set to anything else is left alone, and nothing is sent.
func TestFollowMaxHTLC(t *testing.T) {
	t.Parallel()

	chanPoint := wire.OutPoint{Hash: chainhash.Hash{1}, Index: 2}
	other := wire.OutPoint{Hash: chainhash.Hash{3}, Index: 0}
	const (
		from = lnwire.MilliSatoshi(990_000_000)
		to   = lnwire.MilliSatoshi(1_980_000_000)
	)

	run := func(maxHTLC lnwire.MilliSatoshi, capacity btcutil.Amount) (
		[]discovery.EdgeWithInfo, map[wire.OutPoint]models.ForwardingPolicy) {

		var (
			sent     []discovery.EdgeWithInfo
			policies map[wire.OutPoint]models.ForwardingPolicy
		)
		policy := models.ChannelEdgePolicy{
			Version:                   lnwire.GossipVersion1,
			MessageFlags:              lnwire.ChanUpdateRequiredMaxHtlc,
			MaxHTLC:                   maxHTLC,
			FeeBaseMSat:               1_000,
			FeeProportionalMillionths: 250,
			TimeLockDelta:             80,
			SigBytes:                  []byte{1},
		}
		otherPolicy := policy
		m := Manager{
			ForAllOutgoingChannels: func(_ context.Context,
				cb func(*models.ChannelEdgeInfo,
					*models.ChannelEdgePolicy) error,
				_ func()) error {

				err := cb(&models.ChannelEdgeInfo{
					ChannelPoint: chanPoint, Capacity: capacity,
				}, &policy)
				if err != nil {
					return err
				}

				return cb(&models.ChannelEdgeInfo{
					ChannelPoint: other, Capacity: capacity,
				}, &otherPolicy)
			},
			PropagateChanPolicyUpdate: func(
				e []discovery.EdgeWithInfo) error {

				sent = e

				return nil
			},
			UpdateForwardingPolicies: func(
				p map[wire.OutPoint]models.ForwardingPolicy) {

				policies = p
			},
		}
		found, err := m.FollowMaxHTLC(
			context.Background(), chanPoint,
			[]lnwire.MilliSatoshi{1, from}, to,
		)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, maxHTLC, otherPolicy.MaxHTLC,
			"another channel changed")

		return sent, policies
	}

	// Limited to the earlier value: raised, fees kept, signature cleared.
	sent, policies := run(from, 2_000_000)
	require.Len(t, sent, 1)
	require.Equal(t, to, sent[0].Edge.MaxHTLC)
	require.Equal(t, lnwire.MilliSatoshi(1_000), sent[0].Edge.FeeBaseMSat)
	require.Nil(t, sent[0].Edge.SigBytes)
	require.Equal(t, to, policies[chanPoint].MaxHTLC)
	require.Equal(t, uint32(80), policies[chanPoint].TimeLockDelta)

	// Within the capacity.
	sent, _ = run(from, 1_500_000)
	require.Len(t, sent, 1)
	require.Equal(t, lnwire.MilliSatoshi(1_500_000_000),
		sent[0].Edge.MaxHTLC)

	// Raised already: nothing more.
	sent, policies = run(to, 2_000_000)
	require.Empty(t, sent)
	require.Empty(t, policies)

	// Back down to the opening cap from the one raised to, with a peer
	// that stopped applying the caps.
	down := func() []discovery.EdgeWithInfo {
		var sent []discovery.EdgeWithInfo
		policy := models.ChannelEdgePolicy{
			MessageFlags: lnwire.ChanUpdateRequiredMaxHtlc,
			MaxHTLC:      to,
		}
		m := Manager{
			ForAllOutgoingChannels: func(_ context.Context,
				cb func(*models.ChannelEdgeInfo,
					*models.ChannelEdgePolicy) error,
				_ func()) error {

				return cb(&models.ChannelEdgeInfo{
					ChannelPoint: chanPoint,
					Capacity:     2_000_000,
				}, &policy)
			},
			PropagateChanPolicyUpdate: func(
				e []discovery.EdgeWithInfo) error {

				sent = e

				return nil
			},
			UpdateForwardingPolicies: func(
				map[wire.OutPoint]models.ForwardingPolicy) {
			},
		}
		found, err := m.FollowMaxHTLC(context.Background(), chanPoint,
			[]lnwire.MilliSatoshi{to}, from)
		require.NoError(t, err)
		require.True(t, found)

		return sent
	}
	sent = down()
	require.Len(t, sent, 1)
	require.Equal(t, from, sent[0].Edge.MaxHTLC)

	// Set otherwise by the operator: nothing.
	sent, policies = run(500_000_000, 2_000_000)
	require.Empty(t, sent)
	require.Empty(t, policies)
}

// TestFollowMaxHTLCWithinCapacity checks a max_htlc that was raised and then
// held to the channel's capacity (a raise above it, or a splice-out after the
// raise): it still counts as the cap it came from, so it is brought back down
// when the peer stops applying the caps.
func TestFollowMaxHTLCWithinCapacity(t *testing.T) {
	t.Parallel()

	chanPoint := wire.OutPoint{Hash: chainhash.Hash{1}, Index: 2}
	const (
		opening = lnwire.MilliSatoshi(990_000_000)
		raised  = lnwire.MilliSatoshi(1_980_000_000)
		higher  = lnwire.MilliSatoshi(2_970_000_000)
	)
	follow := func(maxHTLC lnwire.MilliSatoshi, capacity btcutil.Amount,
		from []lnwire.MilliSatoshi,
		to lnwire.MilliSatoshi) lnwire.MilliSatoshi {

		policy := models.ChannelEdgePolicy{
			MessageFlags: lnwire.ChanUpdateRequiredMaxHtlc,
			MaxHTLC:      maxHTLC,
		}
		m := Manager{
			ForAllOutgoingChannels: func(_ context.Context,
				cb func(*models.ChannelEdgeInfo,
					*models.ChannelEdgePolicy) error,
				_ func()) error {

				return cb(&models.ChannelEdgeInfo{
					ChannelPoint: chanPoint, Capacity: capacity,
				}, &policy)
			},
			PropagateChanPolicyUpdate: func(
				[]discovery.EdgeWithInfo) error {

				return nil
			},
			UpdateForwardingPolicies: func(
				map[wire.OutPoint]models.ForwardingPolicy) {
			},
		}
		found, err := m.FollowMaxHTLC(
			context.Background(), chanPoint, from, to,
		)
		require.NoError(t, err)
		require.True(t, found)

		return policy.MaxHTLC
	}

	// Raised to 1,980,000 sat, then a splice-out to 1,500,000 held it to
	// that: withdrawn to the opening cap all the same.
	require.Equal(t, opening, follow(1_500_000_000, 1_500_000,
		[]lnwire.MilliSatoshi{raised}, opening))

	// One held to a capacity a later splice-in grew past is left where
	// it is by a cap's rise, which only moves a value at a cap...
	require.Equal(t, lnwire.MilliSatoshi(1_500_000_000),
		follow(1_500_000_000, 2_500_000,
			[]lnwire.MilliSatoshi{opening, raised}, higher))

	// ...and rises with the capacity when followed from the capacities
	// the channel outgrew, to the new capacity or the cap if lower.
	require.Equal(t, lnwire.MilliSatoshi(2_500_000_000),
		follow(1_500_000_000, 2_500_000,
			[]lnwire.MilliSatoshi{1_000_000_000, 1_500_000_000},
			lnwire.MilliSatoshi(1<<62)))
	require.Equal(t, higher, follow(1_500_000_000, 3_500_000,
		[]lnwire.MilliSatoshi{1_500_000_000}, higher))

	// A value of the operator's below the capacity it was opened at
	// isn't one of those, and stays.
	require.Equal(t, lnwire.MilliSatoshi(700_000_000),
		follow(700_000_000, 2_500_000,
			[]lnwire.MilliSatoshi{1_000_000_000}, higher))

	// A withdrawal below the operator's min_htlc leaves the update as it
	// is rather than send one with min_htlc above max_htlc.
	m := Manager{
		ForAllOutgoingChannels: func(_ context.Context,
			cb func(*models.ChannelEdgeInfo,
				*models.ChannelEdgePolicy) error,
			_ func()) error {

			return cb(&models.ChannelEdgeInfo{
				ChannelPoint: chanPoint, Capacity: 2_000_000,
			}, &models.ChannelEdgePolicy{
				MessageFlags: lnwire.ChanUpdateRequiredMaxHtlc,
				MaxHTLC:      raised,
				MinHTLC:      opening + 1,
			})
		},
		PropagateChanPolicyUpdate: func(
			[]discovery.EdgeWithInfo) error {

			t.Fatal("an update with min_htlc above max_htlc")

			return nil
		},
	}
	found, err := m.FollowMaxHTLC(context.Background(), chanPoint,
		[]lnwire.MilliSatoshi{raised}, opening)
	require.NoError(t, err)
	require.False(t, found, "not found, so it is tried again later")

	// A value of the operator's in between is left alone.
	require.Equal(t, lnwire.MilliSatoshi(1_200_000_000),
		follow(1_200_000_000, 1_500_000,
			[]lnwire.MilliSatoshi{raised}, opening))
}

// TestHtlcAmtLimitsSendingCap checks that the max_htlc an update may set keeps
// to the cap our new HTLCs keep on the channel's connection, where a splice's
// raised cap doesn't apply to them yet, and is otherwise the channel's.
func TestHtlcAmtLimitsSendingCap(t *testing.T) {
	t.Parallel()

	const channelCap = lnwire.MilliSatoshi(1_980_000_000)
	ch := &channeldb.OpenChannel{
		LocalChanCfg: channeldb.ChannelConfig{
			ChannelStateBounds: channeldb.ChannelStateBounds{
				MaxPendingAmount: channelCap,
			},
		},
	}
	limit := func(sendCap lnwire.MilliSatoshi,
		ok bool) lnwire.MilliSatoshi {

		m := Manager{SendingCap: func(*channeldb.OpenChannel) (
			lnwire.MilliSatoshi, bool) {

			return sendCap, ok
		}}
		_, maxAmt, err := m.getHtlcAmtLimits(ch)
		require.NoError(t, err)

		return maxAmt
	}

	require.Equal(t, lnwire.MilliSatoshi(990_000_000),
		limit(990_000_000, true))
	require.Equal(t, channelCap, limit(3_000_000_000, true))
	require.Equal(t, channelCap, limit(990_000_000, false))
	_, maxAmt, err := (&Manager{}).getHtlcAmtLimits(ch)
	require.NoError(t, err)
	require.Equal(t, channelCap, maxAmt)
}
