// Package temporal implements the Temporal-based background workers that
// replace the in-process ticker workers (PLAN.md §4): delta activity sync,
// batched zone sync, and token rotation, driven by Temporal Schedules rather
// than Kubernetes CronJobs.
package temporal

import (
	"fmt"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/strava"
)

// Budget identifies which Strava rate limit budget forces a wait.
// Strava enforces 100 requests / 15-minute window (windows reset at
// :00/:15/:30/:45) and 1000 requests/day (midnight UTC reset).
type Budget string

const (
	BudgetFifteenMin Budget = "15-min"
	BudgetDaily      Budget = "daily"
)

// RateLimitDeferral is a typed deferred result (PLAN.md §4.2): instead of
// blocking in place or failing, quota-aware activities return this to the
// workflow, which sleeps exactly Wait and resumes (or stops the day's work
// on the daily budget).
type RateLimitDeferral struct {
	Budget     Budget
	Wait       time.Duration
	Usage15Min int
	Limit15Min int
	UsageDaily int
	LimitDaily int
}

func (d *RateLimitDeferral) String() string {
	if d == nil {
		return ""
	}
	return fmt.Sprintf("%s budget: %d/%d (15-min), %d/%d (daily), wait %s",
		d.Budget, d.Usage15Min, d.Limit15Min, d.UsageDaily, d.LimitDaily, d.Wait.Round(time.Second))
}

// DeferForRateLimit inspects rate limit usage and returns a deferral when
// the next request must wait. Ordering mirrors the legacy in-process
// workers: the daily budget stops the day's work (resume next UTC day via
// the next scheduled run), the 15-minute budget waits for the window reset.
// Returns nil when there is headroom.
func DeferForRateLimit(info strava.RateLimitInfo) *RateLimitDeferral {
	switch {
	case info.IsApproachingDailyLimit():
		return newDeferral(BudgetDaily, info.TimeUntilDailyReset, info)
	case info.IsApproaching15MinLimit():
		return newDeferral(BudgetFifteenMin, info.TimeUntil15MinReset, info)
	default:
		return nil
	}
}

// FifteenMinDeferral builds a deferral for an already-exhausted 15-minute
// budget (e.g. the API returned 429 after the client's retries were spent).
func FifteenMinDeferral(info strava.RateLimitInfo) *RateLimitDeferral {
	wait := info.RecommendedWait
	if wait <= 0 {
		wait = info.TimeUntil15MinReset
	}
	if wait <= 0 {
		wait = 15 * time.Minute
	}
	return newDeferral(BudgetFifteenMin, wait, info)
}

func newDeferral(budget Budget, wait time.Duration, info strava.RateLimitInfo) *RateLimitDeferral {
	if wait <= 0 {
		switch budget {
		case BudgetDaily:
			wait = info.TimeUntilDailyReset
		case BudgetFifteenMin:
			wait = info.TimeUntil15MinReset
		}
	}
	return &RateLimitDeferral{
		Budget:     budget,
		Wait:       wait,
		Usage15Min: info.Usage15Min,
		Limit15Min: info.Limit15Min,
		UsageDaily: info.UsageDaily,
		LimitDaily: info.LimitDaily,
	}
}
