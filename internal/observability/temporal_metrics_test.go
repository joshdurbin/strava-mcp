package observability

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func TestTemporalMetricsHandler(t *testing.T) {
	reg := prometheus.NewRegistry()
	h := NewTemporalMetricsHandler(reg).WithTags(map[string]string{"task_queue": "strava-mcp"})

	h.Counter("temporal-request").Inc(2)
	h.Counter("temporal-request").Inc(1) // same label set reuses the vec
	h.WithTags(map[string]string{"operation": "Poll"}).Counter("temporal-request").Inc(5)
	h.Gauge("worker_task_slots_available").Update(7)
	h.Timer("activity_execution_latency").Record(1500 * time.Millisecond)

	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, mf := range mfs {
		got[mf.GetName()] = true
	}
	// Same name + same labels reuses the vec: 2 + 1 increments sum to 3.
	for _, mf := range mfs {
		if mf.GetName() == "strava_mcp_temporal_request" {
			if v := mf.GetMetric()[0].GetCounter().GetValue(); v != 3 {
				t.Errorf("counter = %v, want 3", v)
			}
		}
	}
	for _, name := range []string{
		"strava_mcp_temporal_request",
		"strava_mcp_temporal_request_v2",
		"strava_mcp_worker_task_slots_available",
		"strava_mcp_activity_execution_latency_seconds",
	} {
		if !got[name] {
			t.Errorf("missing metric %s; have %v", name, got)
		}
	}
}
