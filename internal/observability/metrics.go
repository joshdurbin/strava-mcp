package observability

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	HTTPRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "strava_mcp_http_requests_total",
		Help: "Total HTTP requests handled by strava-mcp.",
	}, []string{"path", "method", "status"})

	HTTPRequestDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "strava_mcp_http_request_duration_seconds",
		Help:    "HTTP request duration in seconds.",
		Buckets: prometheus.DefBuckets,
	}, []string{"path", "method"})

	SyncRuns = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "strava_mcp_sync_runs_total",
		Help: "Total Strava sync runs.",
	}, []string{"kind", "status"})

	SyncDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "strava_mcp_sync_duration_seconds",
		Help:    "Strava sync duration in seconds.",
		Buckets: prometheus.DefBuckets,
	}, []string{"kind"})

	ActivitiesFetched = promauto.NewCounter(prometheus.CounterOpts{
		Name: "strava_mcp_activities_fetched_total",
		Help: "Total activities fetched from Strava.",
	})

	ActivitiesSaved = promauto.NewCounter(prometheus.CounterOpts{
		Name: "strava_mcp_activities_saved_total",
		Help: "Total activities saved to the database.",
	})

	ZoneBatches = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "strava_mcp_zone_sync_batches_total",
		Help: "Total zone sync batches.",
	}, []string{"status"})

	TokenRefreshes = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "strava_mcp_token_refresh_total",
		Help: "Total Strava token refresh attempts.",
	}, []string{"status"})

	SecretRotations = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "strava_mcp_secret_rotations_total",
		Help: "Total auth Secret rotation outcomes (patched = Secret current, pending = deferred re-run, error = failed).",
	}, []string{"status"})

	LastSuccessfulSync = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "strava_mcp_last_successful_sync_timestamp_seconds",
		Help: "Unix timestamp of the last successful sync.",
	}, []string{"kind"})

	DatabaseOpen = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "strava_mcp_database_open",
		Help: "Whether the configured database opened successfully.",
	}, []string{"driver"})
)

func InstrumentHandler(path string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()

		next.ServeHTTP(recorder, r)

		status := strconv.Itoa(recorder.status)
		HTTPRequests.WithLabelValues(path, r.Method, status).Inc()
		HTTPRequestDuration.WithLabelValues(path, r.Method).Observe(time.Since(start).Seconds())
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}
