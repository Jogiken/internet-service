// Package api defines the controller/agent HTTP API DTOs and a client.
//
// It intentionally has no dependency on internal/redisstore, internal/strongswan
// (govici), or any other implementation package: it is the stable wire
// contract shared by both the pba-controller and pba-agent processes (and by
// any other tooling that wants to talk to the controller over HTTP).
package api

import "time"

// Lease is the wire representation of an allocated port block.
type Lease struct {
	Username    string    `json:"username"`
	VpnIP       string    `json:"vpn_ip"`
	PublicIP    string    `json:"public_ip"`
	PortStart   int       `json:"port_start"`
	PortEnd     int       `json:"port_end"`
	ClientIP    string    `json:"client_ip"`
	PgSessionID int64     `json:"pg_session_id"`
	ConnectedAt time.Time `json:"connected_at"`
	Generation  int64     `json:"generation"`
}

// SAInfo is the wire representation of an active VICI IKE SA, as reported by
// the agent to the controller during reconcile.
type SAInfo struct {
	Username    string `json:"username"`
	VpnIP       string `json:"vpn_ip"`
	ClientIP    string `json:"client_ip"`
	IKEUniqueID string `json:"ike_uniqueid"`
}

// AllocateRequest asks the controller to allocate (or return the existing)
// port block for a VPN IP.
type AllocateRequest struct {
	Username  string `json:"username"`
	VpnIP     string `json:"vpn_ip"`
	ClientIP  string `json:"client_ip"`
	RequestID string `json:"request_id"`
}

// ReleaseRequest asks the controller to release a lease. Generation must
// match the lease's current generation for the release to take effect,
// except that Generation == 0 means "unconditional" (used by reconcile).
type ReleaseRequest struct {
	VpnIP      string `json:"vpn_ip"`
	Generation int64  `json:"generation"`
	RequestID  string `json:"request_id"`
}

// ReconcileRequest carries the agent's current view of active VICI SAs so
// the controller can reconcile Redis/PostgreSQL state against it.
type ReconcileRequest struct {
	ActiveSAs []SAInfo `json:"active_sas"`
}

// LeasesResponse wraps a list of leases, used by both /v1/leases and
// /v1/reconcile responses.
type LeasesResponse struct {
	Leases []Lease `json:"leases"`
}

// AllocateResponse wraps the (possibly pre-existing) lease returned by
// /v1/allocate.
type AllocateResponse struct {
	Lease Lease `json:"lease"`
}

// ErrorResponse is returned for any non-2xx controller API response.
type ErrorResponse struct {
	Error string `json:"error"`
}
