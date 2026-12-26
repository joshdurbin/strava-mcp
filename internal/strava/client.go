package strava

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/logging"
)

const (
	baseURL        = "https://www.strava.com/api/v3"
	perPage        = 200
	requestTimeout = 30 * time.Second
)

// Activity represents a Strava activity from the API
type Activity struct {
	ID      int64 `json:"id"`
	Athlete struct {
		ID int64 `json:"id"`
	} `json:"athlete"`
	Name               string    `json:"name"`
	Distance           float64   `json:"distance"`
	MovingTime         int       `json:"moving_time"`
	ElapsedTime        int       `json:"elapsed_time"`
	TotalElevationGain float64   `json:"total_elevation_gain"`
	Type               string    `json:"type"`
	SportType          string    `json:"sport_type"`
	StartDate          time.Time `json:"start_date"`
	StartDateLocal     time.Time `json:"start_date_local"`
	Timezone           string    `json:"timezone"`
	AverageSpeed       float64   `json:"average_speed"`
	MaxSpeed           float64   `json:"max_speed"`
	AverageCadence     float64   `json:"average_cadence"`
	AverageHeartrate   float64   `json:"average_heartrate"`
	MaxHeartrate       float64   `json:"max_heartrate"`
	Kilojoules         float64   `json:"kilojoules"`
}

// ActivityZone represents zone data from the Strava API
type ActivityZone struct {
	Type                string           `json:"type"` // "heartrate" or "power"
	SensorBased         bool             `json:"sensor_based"`
	DistributionBuckets []TimedZoneRange `json:"distribution_buckets"`
}

// TimedZoneRange represents time spent in a specific zone range
type TimedZoneRange struct {
	Min  int     `json:"min"`
	Max  int     `json:"max"`
	Time float64 `json:"time"` // seconds (API returns float)
}

// RateLimitInfo contains rate limit information from the API
type RateLimitInfo struct {
	Limit15Min    int
	Usage15Min    int
	LimitDaily    int
	UsageDaily    int
	IsRateLimited bool
	// Calculated fields
	TimeUntil15MinReset time.Duration
	TimeUntilDailyReset time.Duration
	RecommendedWait     time.Duration
}

// Buffer to keep from rate limit boundaries (leave room for other operations)
const rateLimitBuffer = 5

// timeUntilNext15MinWindow calculates time until the next 15-minute boundary
// Strava rate limits reset at 0, 15, 30, 45 minutes past each hour
func timeUntilNext15MinWindow(now time.Time) time.Duration {
	// Get current minute within the hour
	minute := now.Minute()
	second := now.Second()
	nano := now.Nanosecond()

	// Find next 15-minute boundary
	nextBoundary := ((minute / 15) + 1) * 15
	if nextBoundary >= 60 {
		nextBoundary = 0
	}

	// Calculate minutes until next boundary
	var minutesUntil int
	if nextBoundary == 0 {
		minutesUntil = 60 - minute
	} else {
		minutesUntil = nextBoundary - minute
	}

	// Convert to duration, subtracting current seconds/nanos
	waitDuration := time.Duration(minutesUntil)*time.Minute -
		time.Duration(second)*time.Second -
		time.Duration(nano)*time.Nanosecond

	// Add a small buffer (2 seconds) to ensure we're past the boundary
	return waitDuration + 2*time.Second
}

// timeUntilMidnightUTC calculates time until midnight UTC (daily reset)
func timeUntilMidnightUTC(now time.Time) time.Duration {
	nowUTC := now.UTC()
	midnight := time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day()+1, 0, 0, 0, 0, time.UTC)
	return midnight.Sub(nowUTC) + 2*time.Second // Add 2 second buffer
}

// ShouldWaitForRateLimit checks if we should wait before making more requests
// Returns the recommended wait duration (0 if no wait needed)
func (info *RateLimitInfo) ShouldWaitForRateLimit() time.Duration {
	return info.RecommendedWait
}

// IsApproaching15MinLimit returns true if we're close to the 15-minute limit
func (info *RateLimitInfo) IsApproaching15MinLimit() bool {
	if info.Limit15Min == 0 {
		return false
	}
	return info.Usage15Min >= info.Limit15Min-rateLimitBuffer
}

// IsApproachingDailyLimit returns true if we're close to the daily limit
func (info *RateLimitInfo) IsApproachingDailyLimit() bool {
	if info.LimitDaily == 0 {
		return false
	}
	return info.UsageDaily >= info.LimitDaily-rateLimitBuffer
}

// FetchResult contains the result of a fetch operation
type FetchResult struct {
	Activities   []Activity
	RateLimit    RateLimitInfo
	Page         int
	TotalFetched int
	Error        error
}

// ErrPremiumRequired indicates the API endpoint requires Strava Summit subscription
var ErrPremiumRequired = fmt.Errorf("strava summit subscription required")

// ErrRateLimited indicates the API returned a 429 rate limit error
var ErrRateLimited = fmt.Errorf("rate limited")

// StatusError reports an unexpected HTTP status returned by the API. The
// Temporal activities classify 4xx StatusErrors as non-retryable (ADR 0003: Temporal owns retries; 429 never surfaces as a StatusError because
// it maps to ErrRateLimited and the typed quota deferrals).
type StatusError struct {
	StatusCode int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("unexpected status code: %d", e.StatusCode)
}

// Client is a Strava API client. It performs exactly one HTTP request per
// call and never retries or blocks on rate limits internally: Temporal
// workflows own retry policies and quota deferrals (ADR 0003), while the
// legacy in-process workers use WaitForRateLimit to block in place.
type Client struct {
	httpClient  *http.Client
	accessToken string
	baseURL     string
	rateMu      sync.RWMutex
	rateLimit   RateLimitInfo
}

// NewClient creates a new Strava API client
func NewClient(accessToken string) *Client {
	return newClient(accessToken, baseURL)
}

// NewClientWithBaseURL creates a new Strava API client with a custom base URL (for testing)
func NewClientWithBaseURL(accessToken, customBaseURL string) *Client {
	return newClient(accessToken, customBaseURL)
}

func newClient(accessToken, baseURL string) *Client {
	return &Client{
		httpClient:  &http.Client{Timeout: requestTimeout},
		accessToken: accessToken,
		baseURL:     baseURL,
	}
}

// do performs a single authenticated GET request against the API and
// returns the response (the caller closes the body) together with the rate
// limit snapshot parsed from this response. Every response updates the
// stored rate limit info (ADR 0003: parseRateLimitHeaders on every
// response), so callers can make proactive budget decisions before the next
// request.
func (c *Client) do(ctx context.Context, url string) (*http.Response, RateLimitInfo, error) {
	log := logging.Logger

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, RateLimitInfo{}, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.accessToken)

	// Log request headers at trace level (-vv)
	if logging.IsTraceEnabled() {
		log.Debug().
			Str("method", req.Method).
			Str("url", req.URL.String()).
			Str("headers", formatHeaders(req.Header)).
			Msg("request headers")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, RateLimitInfo{}, fmt.Errorf("executing request: %w", err)
	}

	rateLimit := c.updateRateLimit(resp)

	// Log response headers at trace level (-vv)
	if logging.IsTraceEnabled() {
		log.Debug().
			Int("status", resp.StatusCode).
			Str("url", resp.Request.URL.Path).
			Str("headers", formatHeaders(resp.Header)).
			Msg("response headers")
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		log.Warn().
			Int("status", resp.StatusCode).
			Str("url", resp.Request.URL.Path).
			Str("15min_usage", fmt.Sprintf("%d/%d", rateLimit.Usage15Min, rateLimit.Limit15Min)).
			Str("daily_usage", fmt.Sprintf("%d/%d", rateLimit.UsageDaily, rateLimit.LimitDaily)).
			Dur("wait_for_reset", rateLimit.TimeUntil15MinReset).
			Msg("rate limited by API")
	}

	return resp, rateLimit, nil
}

// GetRateLimit returns the current rate limit info (with recalculated reset times)
func (c *Client) GetRateLimit() RateLimitInfo {
	c.rateMu.RLock()
	info := c.rateLimit
	c.rateMu.RUnlock()

	// Recalculate reset times based on current time
	now := time.Now()
	info.TimeUntil15MinReset = timeUntilNext15MinWindow(now)
	info.TimeUntilDailyReset = timeUntilMidnightUTC(now)

	// Recalculate recommended wait
	info.RecommendedWait = 0
	if info.Limit15Min > 0 && info.Usage15Min >= info.Limit15Min {
		info.IsRateLimited = true
		info.RecommendedWait = info.TimeUntil15MinReset
	} else if info.LimitDaily > 0 && info.UsageDaily >= info.LimitDaily {
		info.IsRateLimited = true
		info.RecommendedWait = info.TimeUntilDailyReset
	} else if info.IsApproaching15MinLimit() {
		info.RecommendedWait = info.TimeUntil15MinReset
	} else if info.IsApproachingDailyLimit() {
		info.RecommendedWait = info.TimeUntilDailyReset
	}

	return info
}

// WaitForRateLimit blocks until rate limits allow more requests, or context is cancelled
// Returns nil if ready to proceed, or context error if cancelled
func (c *Client) WaitForRateLimit(ctx context.Context) error {
	log := logging.Logger
	rateLimit := c.GetRateLimit()
	waitDuration := rateLimit.ShouldWaitForRateLimit()

	if waitDuration <= 0 {
		return nil
	}

	log.Info().
		Dur("wait", waitDuration).
		Str("15min_usage", fmt.Sprintf("%d/%d", rateLimit.Usage15Min, rateLimit.Limit15Min)).
		Str("daily_usage", fmt.Sprintf("%d/%d", rateLimit.UsageDaily, rateLimit.LimitDaily)).
		Msg("waiting for rate limit window to reset")

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(waitDuration):
		log.Info().Msg("rate limit window reset, resuming")
		return nil
	}
}

// updateRateLimit updates the stored rate limit info from response headers
func (c *Client) updateRateLimit(resp *http.Response) RateLimitInfo {
	rateLimit := parseRateLimitHeaders(resp.Header, time.Now())
	if resp.StatusCode == http.StatusTooManyRequests {
		rateLimit.IsRateLimited = true
	}
	c.rateMu.Lock()
	c.rateLimit = rateLimit
	c.rateMu.Unlock()
	return rateLimit
}

// ProgressCallback is called after each page is fetched
type ProgressCallback func(result FetchResult)

// FetchActivitiesPage fetches a single page of activities (1-based page
// number; afterEpoch=0 applies no time filter). Exposed so Temporal
// workflows can drive paging themselves and commit per page (ADR 0003).
func (c *Client) FetchActivitiesPage(ctx context.Context, page int, afterEpoch int64) ([]Activity, RateLimitInfo, error) {
	return c.fetchActivitiesPage(ctx, page, afterEpoch)
}

// Athlete is the subset of the /athlete response used to pin the sync to the
// configured athlete.
type Athlete struct {
	ID                    int64   `json:"id"`
	Username              string  `json:"username"`
	Firstname             string  `json:"firstname"`
	Lastname              string  `json:"lastname"`
	City                  string  `json:"city,omitempty"`
	State                 string  `json:"state,omitempty"`
	Country               string  `json:"country,omitempty"`
	Sex                   string  `json:"sex,omitempty"`
	Weight                float64 `json:"weight,omitempty"` // kg
	FTP                   int     `json:"ftp,omitempty"`
	MeasurementPreference string  `json:"measurement_preference,omitempty"`
	CreatedAt             string  `json:"created_at,omitempty"`
	// Bikes and Shoes come with /athlete at no extra request cost.
	Bikes []Gear `json:"bikes,omitempty"`
	Shoes []Gear `json:"shoes,omitempty"`
}

// Gear is a bike or pair of shoes as summarised on the athlete profile.
type Gear struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Primary  bool    `json:"primary"`
	Retired  bool    `json:"retired,omitempty"`
	Distance float64 `json:"distance"` // meters, lifetime
}

// ZoneRange is one training zone; Max is -1 for the open-ended top zone.
type ZoneRange struct {
	Min int `json:"min"`
	Max int `json:"max"`
}

// ZoneSet is a list of zones; CustomZones is true when the athlete set them
// by hand rather than using Strava's computed defaults.
type ZoneSet struct {
	CustomZones bool        `json:"custom_zones"`
	Zones       []ZoneRange `json:"zones"`
}

// AthleteZones is the /athlete/zones response (needs profile:read_all).
type AthleteZones struct {
	HeartRate *ZoneSet `json:"heart_rate,omitempty"`
	Power     *ZoneSet `json:"power,omitempty"`
}

// FetchAthleteZones returns the athlete's heart rate and power zone settings.
func (c *Client) FetchAthleteZones(ctx context.Context) (AthleteZones, RateLimitInfo, error) {
	resp, rateLimit, err := c.do(ctx, c.baseURL+"/athlete/zones")
	if err != nil {
		return AthleteZones{}, RateLimitInfo{}, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusTooManyRequests:
		return AthleteZones{}, rateLimit, ErrRateLimited
	default:
		return AthleteZones{}, rateLimit, &StatusError{StatusCode: resp.StatusCode}
	}

	var zones AthleteZones
	if err := json.NewDecoder(resp.Body).Decode(&zones); err != nil {
		return AthleteZones{}, rateLimit, fmt.Errorf("decoding response: %w", err)
	}
	return zones, rateLimit, nil
}

// ActivityTotals is one of Strava's pre-computed totals blocks.
type ActivityTotals struct {
	Count            int     `json:"count"`
	Distance         float64 `json:"distance"`
	MovingTime       int     `json:"moving_time"`
	ElapsedTime      int     `json:"elapsed_time"`
	ElevationGain    float64 `json:"elevation_gain"`
	AchievementCount int     `json:"achievement_count,omitempty"`
}

// AthleteStats is the /athletes/{id}/stats response.
type AthleteStats struct {
	BiggestRideDistance       float64        `json:"biggest_ride_distance"`
	BiggestClimbElevationGain float64        `json:"biggest_climb_elevation_gain"`
	RecentRideTotals          ActivityTotals `json:"recent_ride_totals"`
	RecentRunTotals           ActivityTotals `json:"recent_run_totals"`
	RecentSwimTotals          ActivityTotals `json:"recent_swim_totals"`
	YTDRideTotals             ActivityTotals `json:"ytd_ride_totals"`
	YTDRunTotals              ActivityTotals `json:"ytd_run_totals"`
	YTDSwimTotals             ActivityTotals `json:"ytd_swim_totals"`
	AllRideTotals             ActivityTotals `json:"all_ride_totals"`
	AllRunTotals              ActivityTotals `json:"all_run_totals"`
	AllSwimTotals             ActivityTotals `json:"all_swim_totals"`
}

// FetchAthleteStats returns Strava's totals for the athlete (recent, YTD, all-time).
func (c *Client) FetchAthleteStats(ctx context.Context, athleteID int64) (AthleteStats, RateLimitInfo, error) {
	resp, rateLimit, err := c.do(ctx, fmt.Sprintf("%s/athletes/%d/stats", c.baseURL, athleteID))
	if err != nil {
		return AthleteStats{}, RateLimitInfo{}, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusTooManyRequests:
		return AthleteStats{}, rateLimit, ErrRateLimited
	default:
		return AthleteStats{}, rateLimit, &StatusError{StatusCode: resp.StatusCode}
	}

	var stats AthleteStats
	if err := json.NewDecoder(resp.Body).Decode(&stats); err != nil {
		return AthleteStats{}, rateLimit, fmt.Errorf("decoding response: %w", err)
	}
	return stats, rateLimit, nil
}

// FetchAthlete returns the athlete that owns the access token.
func (c *Client) FetchAthlete(ctx context.Context) (Athlete, RateLimitInfo, error) {
	resp, rateLimit, err := c.do(ctx, c.baseURL+"/athlete")
	if err != nil {
		return Athlete{}, RateLimitInfo{}, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusTooManyRequests:
		return Athlete{}, rateLimit, ErrRateLimited
	default:
		return Athlete{}, rateLimit, &StatusError{StatusCode: resp.StatusCode}
	}

	var athlete Athlete
	if err := json.NewDecoder(resp.Body).Decode(&athlete); err != nil {
		return Athlete{}, rateLimit, fmt.Errorf("decoding response: %w", err)
	}
	return athlete, rateLimit, nil
}

// FetchAllActivities fetches all activities from the authenticated user's account
func (c *Client) FetchAllActivities(ctx context.Context, progress ProgressCallback) ([]Activity, error) {
	var allActivities []Activity
	page := 1

	for {
		activities, rateLimit, err := c.fetchActivitiesPage(ctx, page, 0)

		result := FetchResult{
			Activities:   activities,
			RateLimit:    rateLimit,
			Page:         page,
			TotalFetched: len(allActivities) + len(activities),
		}

		if progress != nil {
			progress(result)
		}

		if err != nil {
			return allActivities, err
		}

		if len(activities) == 0 {
			break
		}

		allActivities = append(allActivities, activities...)
		page++
	}

	return allActivities, nil
}

// FetchActivitiesSince fetches activities since a given timestamp (for delta sync)
func (c *Client) FetchActivitiesSince(ctx context.Context, since time.Time, progress ProgressCallback) ([]Activity, error) {
	var allActivities []Activity
	page := 1
	afterEpoch := since.Unix()

	for {
		activities, rateLimit, err := c.fetchActivitiesPage(ctx, page, afterEpoch)

		result := FetchResult{
			Activities:   activities,
			RateLimit:    rateLimit,
			Page:         page,
			TotalFetched: len(allActivities) + len(activities),
		}

		if progress != nil {
			progress(result)
		}

		if err != nil {
			return allActivities, err
		}

		if len(activities) == 0 {
			break
		}

		allActivities = append(allActivities, activities...)
		page++
	}

	return allActivities, nil
}

// FetchActivityZones fetches zone data for a specific activity
// Note: This endpoint requires Strava Summit (premium) subscription
func (c *Client) FetchActivityZones(ctx context.Context, activityID int64) ([]ActivityZone, error) {
	url := fmt.Sprintf("%s/activities/%d/zones", c.baseURL, activityID)

	resp, _, err := c.do(ctx, url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// 402 Payment Required - requires Strava Summit subscription
	if resp.StatusCode == http.StatusPaymentRequired {
		return nil, ErrPremiumRequired
	}

	// 429 rate limited - surfaced to the caller (Temporal defers, legacy waits)
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, ErrRateLimited
	}

	if resp.StatusCode == http.StatusNotFound {
		return nil, nil // No zone data available for this activity
	}

	if resp.StatusCode != http.StatusOK {
		return nil, &StatusError{StatusCode: resp.StatusCode}
	}

	var zones []ActivityZone
	if err := json.NewDecoder(resp.Body).Decode(&zones); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}

	return zones, nil
}

func (c *Client) fetchActivitiesPage(ctx context.Context, page int, after int64) ([]Activity, RateLimitInfo, error) {
	url := fmt.Sprintf("%s/athlete/activities?page=%d&per_page=%d", c.baseURL, page, perPage)
	if after > 0 {
		url += fmt.Sprintf("&after=%d", after)
	}

	resp, rateLimit, err := c.do(ctx, url)
	if err != nil {
		return nil, RateLimitInfo{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, rateLimit, ErrRateLimited
	}

	if resp.StatusCode != http.StatusOK {
		return nil, rateLimit, &StatusError{StatusCode: resp.StatusCode}
	}

	var activities []Activity
	if err := json.NewDecoder(resp.Body).Decode(&activities); err != nil {
		return nil, rateLimit, fmt.Errorf("decoding response: %w", err)
	}

	return activities, rateLimit, nil
}

// minPositive returns the minimum of two values, preferring positive values.
// If one value is zero/unset, returns the other. If both are positive, returns the minimum.
func minPositive(a, b int) int {
	if a <= 0 {
		return b
	}
	if b <= 0 {
		return a
	}
	if a < b {
		return a
	}
	return b
}

func parseRateLimitHeaders(headers http.Header, now time.Time) RateLimitInfo {
	var info RateLimitInfo

	// Strava returns two sets of rate limit headers:
	// 1. X-RateLimit-* - General rate limits (higher)
	// 2. X-ReadRateLimit-* - Read-specific rate limits (lower, more restrictive)
	// Format: "15min_limit,daily_limit" and "15min_usage,daily_usage"
	// We need to use the more restrictive of the two.

	// Parse general rate limits
	var generalLimit15Min, generalLimitDaily int
	if limitHeader := headers.Get("X-RateLimit-Limit"); limitHeader != "" {
		parts := strings.Split(limitHeader, ",")
		if len(parts) >= 1 {
			generalLimit15Min, _ = strconv.Atoi(parts[0])
		}
		if len(parts) >= 2 {
			generalLimitDaily, _ = strconv.Atoi(parts[1])
		}
	}

	var generalUsage15Min, generalUsageDaily int
	if usageHeader := headers.Get("X-RateLimit-Usage"); usageHeader != "" {
		parts := strings.Split(usageHeader, ",")
		if len(parts) >= 1 {
			generalUsage15Min, _ = strconv.Atoi(parts[0])
		}
		if len(parts) >= 2 {
			generalUsageDaily, _ = strconv.Atoi(parts[1])
		}
	}

	// Parse read-specific rate limits (more restrictive)
	var readLimit15Min, readLimitDaily int
	if limitHeader := headers.Get("X-ReadRateLimit-Limit"); limitHeader != "" {
		parts := strings.Split(limitHeader, ",")
		if len(parts) >= 1 {
			readLimit15Min, _ = strconv.Atoi(parts[0])
		}
		if len(parts) >= 2 {
			readLimitDaily, _ = strconv.Atoi(parts[1])
		}
	}

	var readUsage15Min, readUsageDaily int
	if usageHeader := headers.Get("X-ReadRateLimit-Usage"); usageHeader != "" {
		parts := strings.Split(usageHeader, ",")
		if len(parts) >= 1 {
			readUsage15Min, _ = strconv.Atoi(parts[0])
		}
		if len(parts) >= 2 {
			readUsageDaily, _ = strconv.Atoi(parts[1])
		}
	}

	// Use the more restrictive limits (minimum of general and read limits)
	// and the higher usage values (maximum, representing worst case)
	info.Limit15Min = minPositive(generalLimit15Min, readLimit15Min)
	info.LimitDaily = minPositive(generalLimitDaily, readLimitDaily)
	info.Usage15Min = max(generalUsage15Min, readUsage15Min)
	info.UsageDaily = max(generalUsageDaily, readUsageDaily)

	// Calculate time until rate limit windows reset
	info.TimeUntil15MinReset = timeUntilNext15MinWindow(now)
	info.TimeUntilDailyReset = timeUntilMidnightUTC(now)

	// Determine recommended wait time based on current usage
	info.RecommendedWait = 0

	// Check if we've hit or are approaching limits
	if info.Limit15Min > 0 && info.Usage15Min >= info.Limit15Min {
		info.IsRateLimited = true
		info.RecommendedWait = info.TimeUntil15MinReset
	} else if info.LimitDaily > 0 && info.UsageDaily >= info.LimitDaily {
		info.IsRateLimited = true
		info.RecommendedWait = info.TimeUntilDailyReset
	} else if info.IsApproaching15MinLimit() {
		// Approaching 15-min limit - recommend waiting for reset
		info.RecommendedWait = info.TimeUntil15MinReset
	} else if info.IsApproachingDailyLimit() {
		// Approaching daily limit - recommend waiting for reset
		info.RecommendedWait = info.TimeUntilDailyReset
	}

	return info
}

// formatHeaders formats HTTP headers for logging, redacting sensitive values
func formatHeaders(headers http.Header) string {
	if len(headers) == 0 {
		return "{}"
	}

	// Get sorted keys for consistent output
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var sb strings.Builder
	sb.WriteString("{")
	first := true
	for _, k := range keys {
		if !first {
			sb.WriteString(", ")
		}
		first = false

		// Redact sensitive headers
		value := strings.Join(headers[k], ", ")
		lowerKey := strings.ToLower(k)
		if lowerKey == "authorization" || lowerKey == "cookie" || lowerKey == "set-cookie" {
			value = "[REDACTED]"
		}

		sb.WriteString(fmt.Sprintf("%s: %q", k, value))
	}
	sb.WriteString("}")
	return sb.String()
}
