package services

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	cs "github.com/webtor-io/common-services"
)

// RegisterPGPoolMetrics exposes go-pg PoolStats, read on scrape without a
// query. Nothing is registered without a PG.
func RegisterPGPoolMetrics(pg *cs.PG) {
	db := pg.Get()
	if db == nil {
		return
	}
	opts := func(name, help string) prometheus.Opts {
		return prometheus.Opts{Namespace: metricsNamespace, Name: name, Help: help}
	}
	promauto.NewGaugeFunc(prometheus.GaugeOpts(opts("pg_pool_total_conns", "Connections in the PG pool.")),
		func() float64 { return float64(db.PoolStats().TotalConns) })
	promauto.NewGaugeFunc(prometheus.GaugeOpts(opts("pg_pool_idle_conns", "Idle connections in the PG pool.")),
		func() float64 { return float64(db.PoolStats().IdleConns) })
	promauto.NewCounterFunc(prometheus.CounterOpts(opts("pg_pool_hits_total", "Times a free PG pool connection was found.")),
		func() float64 { return float64(db.PoolStats().Hits) })
	promauto.NewCounterFunc(prometheus.CounterOpts(opts("pg_pool_misses_total", "Times no free PG pool connection was found.")),
		func() float64 { return float64(db.PoolStats().Misses) })
	promauto.NewCounterFunc(prometheus.CounterOpts(opts("pg_pool_timeouts_total", "Times waiting for a PG pool connection timed out.")),
		func() float64 { return float64(db.PoolStats().Timeouts) })
}
