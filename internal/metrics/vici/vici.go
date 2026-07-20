// Package vici holds Prometheus metrics owned by the agent: strongSwan VICI
// session counts and per-user traffic counters.
package vici

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	IKESACount = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pba_ike_sa_count",
		Help: "Number of active IKE SAs as reported by VICI.",
	})
	UserBytesIn = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "pba_user_bytes_in",
		Help: "Total bytes received by user over VPN since SA establishment.",
	}, []string{"username", "vpn_ip"})
	UserBytesOut = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "pba_user_bytes_out",
		Help: "Total bytes sent by user over VPN since SA establishment.",
	}, []string{"username", "vpn_ip"})
)
