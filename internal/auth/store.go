package auth

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Strava credentials and the rotating token set live in exactly one place
// (ADR 0013): the pre-created Kubernetes auth Secret in a cluster, or a
// directory of one-file-per-key files for local development. They are never
// stored in Postgres.

// Keys of the credential set, identical in the Secret and in local files.
const (
	KeyClientID     = "STRAVA_CLIENT_ID"
	KeyClientSecret = "STRAVA_CLIENT_SECRET"
	KeyAccessToken  = "STRAVA_ACCESS_TOKEN"
	KeyRefreshToken = "STRAVA_REFRESH_TOKEN"
	KeyExpiresAt    = "STRAVA_TOKEN_EXPIRES_AT"
)

var (
	// ErrNotAuthenticated means the store holds no usable credential set.
	ErrNotAuthenticated = errors.New("not authenticated: run `strava-mcp auth bootstrap` and store the result in the auth Secret")

	// ErrConflict means the store changed since it was loaded (compare-and-swap
	// failed). Callers reload and decide again.
	ErrConflict = errors.New("credential store changed concurrently")

	// ErrSaveFailed wraps failures to persist refreshed tokens. After a
	// successful Strava refresh this is the dangerous window: the new refresh
	// token exists only in memory.
	ErrSaveFailed = errors.New("saving refreshed tokens failed")
)

// Credentials is the full credential set.
type Credentials struct {
	ClientID     string
	ClientSecret string
	AccessToken  string
	RefreshToken string
	ExpiresAt    int64
}

// Validate reports whether the set is complete enough to call Strava and refresh.
func (c Credentials) Validate() error {
	var missing []string
	for key, v := range map[string]string{
		KeyClientID: c.ClientID, KeyClientSecret: c.ClientSecret,
		KeyAccessToken: c.AccessToken, KeyRefreshToken: c.RefreshToken,
	} {
		if v == "" {
			missing = append(missing, key)
		}
	}
	if c.ExpiresAt == 0 {
		missing = append(missing, KeyExpiresAt)
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w (missing: %s)", ErrNotAuthenticated, strings.Join(missing, ", "))
	}
	return nil
}

// Snapshot is a loaded credential set plus the version token used for
// compare-and-swap writes.
type Snapshot struct {
	Credentials
	Version string

	// noAnnotations records that the backing Kubernetes Secret has no
	// annotations map yet (JSON Patch cannot add a member to a missing parent).
	noAnnotations bool
}

// TokenStore persists the credential set.
type TokenStore interface {
	// Load reads the current credentials and their version.
	Load(ctx context.Context) (*Snapshot, error)
	// SaveTokens writes the rotated token triple only if the store is still at
	// expected.Version; otherwise it returns ErrConflict. Client credentials
	// are never touched.
	SaveTokens(ctx context.Context, expected *Snapshot, tokens *TokenResponse) error
}

func parseExpiresAt(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parsing %s: %w", KeyExpiresAt, err)
	}
	return n, nil
}

func credentialsFromMap(data map[string]string) (Credentials, error) {
	expires, err := parseExpiresAt(data[KeyExpiresAt])
	if err != nil {
		return Credentials{}, err
	}
	return Credentials{
		ClientID:     strings.TrimSpace(data[KeyClientID]),
		ClientSecret: strings.TrimSpace(data[KeyClientSecret]),
		AccessToken:  strings.TrimSpace(data[KeyAccessToken]),
		RefreshToken: strings.TrimSpace(data[KeyRefreshToken]),
		ExpiresAt:    expires,
	}, nil
}
