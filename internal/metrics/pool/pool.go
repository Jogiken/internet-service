// Package pool holds Prometheus metrics owned by the controller: port pool
// occupancy and allocation/release counters.
package pool

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	ActiveLeases = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pba_active_leases",
		Help: "Number of active PBA leases.",
	})
	FreeSlots = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pba_free_slots",
		Help: "Number of free port slots in the pool.",
	})
	TotalSlots = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pba_total_slots",
		Help: "Total number of port slots.",
	})
	FreeRatio = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pba_free_ratio",
		Help: "Ratio of free to total port slots (0.0-1.0).",
	})
	AllocationsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pba_allocations_total",
		Help: "Total port block allocations since controller start.",
	})
	ReleasesTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pba_releases_total",
		Help: "Total port block releases since controller start.",
	})
)
