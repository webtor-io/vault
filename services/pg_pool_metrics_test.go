package services

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

func TestPGPoolMetrics(t *testing.T) {
	gathered := func() map[string]float64 {
		mfs, err := prometheus.DefaultGatherer.Gather()
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]float64{}
		for _, mf := range mfs {
			for _, m := range mf.GetMetric() {
				got[mf.GetName()] = m.GetGauge().GetValue() + m.GetCounter().GetValue()
			}
		}
		return got
	}

	RegisterPGPoolMetrics(pgAt(t, "", ""))
	if _, ok := gathered()["vault_pg_pool_total_conns"]; ok {
		t.Fatal("registered without a PG")
	}

	RegisterPGPoolMetrics(pgAt(t, "127.0.0.1", "1"))
	got := gathered()
	for _, n := range []string{
		"vault_pg_pool_total_conns", "vault_pg_pool_idle_conns",
		"vault_pg_pool_hits_total", "vault_pg_pool_misses_total", "vault_pg_pool_timeouts_total",
	} {
		if _, ok := got[n]; !ok {
			t.Errorf("%s is not registered", n)
		}
	}
	if v := got["vault_pg_pool_total_conns"]; v != 0 {
		t.Errorf("vault_pg_pool_total_conns = %v, want 0", v)
	}
}
