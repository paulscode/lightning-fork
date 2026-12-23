package peer

import (
	"fmt"
	"time"

	"github.com/btcsuite/btcd/wire"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwire"
)

// After a splice raises a channel's max_htlc_value_in_flight_msat, our own
// new HTLCs keep the cap before it on the connection the rise comes in at
// (bolts#20's sending cap), and go up to it from the next channel_reestablish
// exchange. BOLT 2 lets a node disconnect and reconnect for that; nothing
// else brings in a channel_reestablish. Without it, payments above the old
// cap find no route over the channel until the connection drops on its own.
//
// So once every channel with the peer is idle (no HTLCs or unsigned updates,
// no splice or close under way) the node drops the connection, and the
// server's persistent connection, or the peer, reconnects it. The server
// allows it a bounded number of times for a channel and cap
// (Config.SpliceCapReconnect), so a peer whose channel_reestablish keeps
// naming less than it locked can't make it loop.
var (
	// capReconnectDelay is how long after the channel_reestablish
	// exchange the connection is first looked at: the splice's
	// retransmissions and the channel_update that follows the cap go
	// first.
	capReconnectDelay = 30 * time.Second

	// capReconnectRetry is how often a busy connection is looked at
	// again.
	capReconnectRetry = time.Minute

	// capReconnectWait is how long a connection may stay busy before the
	// reconnection is given up, to be tried at the next one.
	capReconnectWait = time.Hour
)

// sendingCapPending is the link's Config.SendingCapPending for a channel:
// it starts, once per connection, the wait for the connection to be idle,
// then drops it so the raised cap comes in at the next channel_reestablish.
func (p *Brontide) sendingCapPending(chanPoint wire.OutPoint, now,
	next lnwire.MilliSatoshi) {

	if p.cfg.SpliceCapReconnect == nil {
		return
	}
	if !p.capReconnect.CompareAndSwap(false, true) {
		return
	}

	p.log.Infof("ChannelPoint(%v): our HTLCs keep an in-flight cap of %v "+
		"on this connection and may go up to %v from the next; "+
		"reconnecting once the connection is idle", chanPoint, now,
		next)

	delay, retry := capReconnectDelay, capReconnectRetry
	deadline := time.Now().Add(capReconnectWait)
	p.cg.WgAdd(1)
	go func() {
		defer p.cg.WgDone()

		p.reconnectForCap(chanPoint, next, delay, retry, deadline)
	}()
}

// reconnectForCap waits for the connection to be idle, looking at it after
// delay and then every retry until deadline, and drops it if the server
// allows it.
func (p *Brontide) reconnectForCap(chanPoint wire.OutPoint,
	next lnwire.MilliSatoshi, delay, retry time.Duration,
	deadline time.Time) {

	wait := delay
	for {
		select {
		case <-time.After(wait):
		case <-p.cg.Done():
			return
		}
		wait = retry

		busy := p.capReconnectBusy()
		if busy == "" {
			break
		}
		if time.Now().After(deadline) {
			p.log.Infof("ChannelPoint(%v): not reconnecting for "+
				"the in-flight cap %v, the connection stayed "+
				"busy (%s)", chanPoint, next, busy)

			return
		}
		p.log.Debugf("ChannelPoint(%v): reconnection for the "+
			"in-flight cap waits: %s", chanPoint, busy)
	}

	if !p.cfg.SpliceCapReconnect(p.PubKey(), p.Inbound(), chanPoint,
		next) {

		p.log.Infof("ChannelPoint(%v): not reconnecting for the "+
			"in-flight cap %v", chanPoint, next)

		return
	}

	go p.Disconnect(fmt.Errorf("reconnecting so our HTLCs on "+
		"ChannelPoint(%v) go up to the in-flight cap %v a splice "+
		"raised", chanPoint, next))
}

// capReconnectBusy says why dropping the connection now would disturb a
// channel with the peer, empty when nothing would: a channel with HTLCs or
// updates not yet signed on both commitments, a splice or a close under way.
func (p *Brontide) capReconnectBusy() string {
	busy := ""
	p.activeChannels.Range(func(id lnwire.ChannelID,
		c *lnwallet.LightningChannel) bool {

		// A pending channel (nil) waits for its confirmations
		// across connections alike.
		if c != nil && !c.IsChannelClean() {
			busy = fmt.Sprintf("channel %v has HTLCs or updates "+
				"in flight", id)
		}

		return busy == ""
	})
	if busy != "" {
		return busy
	}

	p.activeChanCloses.Range(func(id lnwire.ChannelID,
		_ chanCloserFsm) bool {

		busy = fmt.Sprintf("channel %v is closing", id)

		return false
	})
	if busy != "" {
		return busy
	}

	p.spliceMtx.Lock()
	defer p.spliceMtx.Unlock()
	for id, m := range p.spliceMachines {
		if m.Busy() {
			return fmt.Sprintf("channel %v is splicing", id)
		}
	}

	return ""
}
