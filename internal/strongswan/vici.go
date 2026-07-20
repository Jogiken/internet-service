package strongswan

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/strongswan/govici/vici"
)

// SAInfo holds the VPN username, assigned virtual IP, client IP, and IKE SA
// unique ID extracted from a VICI event or list-sas entry.
//
// IKEUniqueID ("uniqueid" in VICI messages) identifies the IKE_SA itself
// (not the CHILD_SA). It survives CHILD_SA rekeys but changes across IKE
// reauthentication / make-before-break, so it is suitable as an
// idempotency-key seed for a given "session" of a VPN connection (§12).
type SAInfo struct {
	Username    string
	VpnIP       string
	ClientIP    string
	IKEUniqueID string
}

// SAStats holds per-user traffic counters from VICI child SA stats.
type SAStats struct {
	Username string
	VpnIP    string
	BytesIn  int64
	BytesOut int64
}

// VICIEvent wraps an SAInfo with a direction flag.
type VICIEvent struct {
	Info SAInfo
	Up   bool
}

// Client wraps a govici session.
type Client struct {
	socketPath string
	session    *vici.Session
}

// New connects to the VICI socket and returns a Client.
func New(socketPath string) (*Client, error) {
	sess, err := vici.NewSession(vici.WithSocketPath(socketPath))
	if err != nil {
		return nil, fmt.Errorf("vici connect %s: %w", socketPath, err)
	}
	return &Client{socketPath: socketPath, session: sess}, nil
}

// Close releases the VICI session.
func (c *Client) Close() error {
	return c.session.Close()
}

// ListActiveSAs queries list-sas and returns all current IKE SAs that have
// an EAP username and a virtual IP assigned.
//
// TODO: verify field names (remote-eap-id, vips) on a real charon instance.
// Run: swanctl --list-sas --raw  after a test VPN connection.
func (c *Client) ListActiveSAs(ctx context.Context) ([]SAInfo, error) {
	msg := vici.NewMessage()
	ms, err := c.session.StreamedCommandRequest("list-sas", "list-sa", msg)
	if err != nil {
		return nil, fmt.Errorf("list-sas: %w", err)
	}

	var result []SAInfo
	for _, m := range ms.Messages() {
		// Each list-sa message has IKE SA names as top-level keys.
		// The value is a *vici.Message containing the SA fields.
		for _, ikeKey := range m.Keys() {
			ikeSA, ok := m.Get(ikeKey).(*vici.Message)
			if !ok {
				continue
			}
			info := extractFromMessage(ikeSA)
			if info.Username != "" && info.VpnIP != "" {
				result = append(result, info)
			}
		}
	}
	return result, nil
}

// ListSAStats queries list-sas and returns per-user byte counters from child SA stats.
func (c *Client) ListSAStats(ctx context.Context) ([]SAStats, error) {
	msg := vici.NewMessage()
	ms, err := c.session.StreamedCommandRequest("list-sas", "list-sa", msg)
	if err != nil {
		return nil, fmt.Errorf("list-sas stats: %w", err)
	}

	var result []SAStats
	for _, m := range ms.Messages() {
		for _, ikeKey := range m.Keys() {
			ikeSA, ok := m.Get(ikeKey).(*vici.Message)
			if !ok {
				continue
			}
			info := extractFromMessage(ikeSA)
			if info.Username == "" || info.VpnIP == "" {
				continue
			}
			stat := SAStats{Username: info.Username, VpnIP: info.VpnIP}
			childSAs, ok := ikeSA.Get("child-sas").(*vici.Message)
			if ok {
				for _, childKey := range childSAs.Keys() {
					childSA, ok := childSAs.Get(childKey).(*vici.Message)
					if !ok {
						continue
					}
					if v, ok := childSA.Get("bytes-in").(string); ok {
						if n, err := strconv.ParseInt(v, 10, 64); err == nil {
							stat.BytesIn += n
						}
					}
					if v, ok := childSA.Get("bytes-out").(string); ok {
						if n, err := strconv.ParseInt(v, 10, 64); err == nil {
							stat.BytesOut += n
						}
					}
				}
			}
			result = append(result, stat)
		}
	}
	return result, nil
}

// ConfirmSAGone queries list-sas and reports whether vpnIP currently has no
// active SA. Used before releasing a lease on a child-down event: the
// child-updown "down" event is per-CHILD_SA, not per-login/logout (rekey,
// reauth, and make-before-break all generate down events for a still-online
// user), so a fresh snapshot must confirm the VPN IP is truly gone before
// the agent tells the controller to release it (§12).
func (c *Client) ConfirmSAGone(ctx context.Context, vpnIP string) (bool, error) {
	sas, err := c.ListActiveSAs(ctx)
	if err != nil {
		return false, fmt.Errorf("confirm sa gone %s: %w", vpnIP, err)
	}
	for _, sa := range sas {
		if sa.VpnIP == vpnIP {
			return false, nil
		}
	}
	return true, nil
}

// Subscribe listens for child-updown events and sends them to the events channel.
// It blocks until ctx is cancelled or an error occurs.
//
// TODO: verify event name and field values on a real charon instance.
// Run: swanctl --listen  while connecting/disconnecting a client.
func (c *Client) Subscribe(ctx context.Context, events chan<- VICIEvent) error {
	if err := c.session.Subscribe("child-updown"); err != nil {
		return fmt.Errorf("subscribe child-updown: %w", err)
	}
	defer func() { _ = c.session.Unsubscribe("child-updown") }()

	for {
		evt, err := c.session.NextEvent(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("next event: %w", err)
		}

		info := extractSAInfo(evt.Message)
		if info.Username == "" || info.VpnIP == "" {
			continue
		}

		// "up" key is present in connect events, absent in disconnect events.
		// TODO: verify this field name/value on a real charon instance.
		up := evt.Message.Get("up") != nil

		select {
		case events <- VICIEvent{Info: info, Up: up}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// RunWithReconnect runs Subscribe in a loop, reconnecting after failures.
//
// onConnect, if non-nil, is invoked synchronously right after each
// successful (re)connect, before Subscribe starts blocking on events. Per
// §12, a VICI reconnect must be followed by a full reconcile before event
// processing resumes; onConnect is expected to be a fast, non-blocking
// signal (e.g. writing to a buffered channel) so that the actual reconcile
// runs serialized with event/ticker handling in the caller's own select
// loop, not concurrently from this goroutine.
func RunWithReconnect(
	ctx context.Context,
	socketPath string,
	reconnectDelay time.Duration,
	events chan<- VICIEvent,
	onConnect func(),
	logf func(string, ...interface{}),
) {
	for {
		c, err := New(socketPath)
		if err != nil {
			logf("vici connect failed: %v; retrying in %s", err, reconnectDelay)
		} else {
			logf("vici connected to %s", socketPath)
			if onConnect != nil {
				onConnect()
			}
			if err := c.Subscribe(ctx, events); err != nil && ctx.Err() == nil {
				logf("vici subscribe ended: %v; reconnecting in %s", err, reconnectDelay)
			}
			_ = c.Close()
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(reconnectDelay):
		}
	}
}

// extractSAInfo parses a VICI message for username and virtual IP.
// The child-updown event wraps the IKE SA under its name as a key.
//
// TODO: verify field names (remote-eap-id, vips) on a real charon instance.
func extractSAInfo(m *vici.Message) SAInfo {
	if m == nil {
		return SAInfo{}
	}
	// child-updown wraps the IKE SA message under its name key.
	for _, key := range m.Keys() {
		ikeSA, ok := m.Get(key).(*vici.Message)
		if !ok {
			continue
		}
		info := extractFromMessage(ikeSA)
		if info.Username != "" && info.VpnIP != "" {
			return info
		}
	}
	// Fallback: try top-level fields directly.
	return extractFromMessage(m)
}

// extractFromMessage extracts username and VPN IP from an IKE SA message.
//
// TODO: confirm field names on a real charon instance:
//   - "remote-eap-id": EAP username (may be "remote-id" for non-EAP auth)
//   - "vips": []string list of assigned virtual IPs
func extractFromMessage(m *vici.Message) SAInfo {
	var info SAInfo

	// "uniqueid" identifies the IKE_SA and is confirmed present on both
	// list-sas entries and child-updown event messages.
	if v, ok := m.Get("uniqueid").(string); ok && v != "" {
		info.IKEUniqueID = v
	}

	// Prefer EAP identity (EAP-MSCHAPv2); fall back to IKEv2 remote-id for
	// certificate-authenticated clients where remote-eap-id is absent.
	if v, ok := m.Get("remote-eap-id").(string); ok && v != "" {
		info.Username = v
	} else if v, ok := m.Get("remote-id").(string); ok && v != "" && net.ParseIP(v) == nil {
		// Use remote-id only if it is not a bare IP address.
		info.Username = v
	}

	if v, ok := m.Get("remote-host").(string); ok && v != "" {
		info.ClientIP = v
	}

	// "remote-vips" is a []string list of virtual IPs assigned to the client.
	// Confirmed field name from swanctl --list-sas --raw output.
	if vips, ok := m.Get("remote-vips").([]string); ok {
		for _, ipStr := range vips {
			if ip := net.ParseIP(ipStr); ip != nil {
				info.VpnIP = ip.String()
				break
			}
		}
	}
	return info
}
