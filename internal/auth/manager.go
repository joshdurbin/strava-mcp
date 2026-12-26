package auth

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Locker runs fn while holding the cluster-wide single-rotator lock and
// reports whether the lock was acquired (false = another process holds it, fn
// was not run). A nil Locker means no lock (single process, local dev).
type Locker func(ctx context.Context, fn func() error) (acquired bool, err error)

// RefreshFunc exchanges a refresh token for a new token set.
type RefreshFunc func(ctx context.Context, clientID, clientSecret, refreshToken string) (*TokenResponse, error)

// Manager hands out valid access tokens and rotates them. Strava rotates
// refresh tokens on every refresh, so exactly one process may refresh at a
// time (the Locker) and the new set must be saved before it is used again.
type Manager struct {
	Store   TokenStore
	Lock    Locker
	Refresh RefreshFunc

	// Wait bounds how long AccessToken waits for another process's refresh.
	Wait time.Duration
	// Poll is the reload interval while waiting.
	Poll time.Duration
	// Now overrides the clock (tests).
	Now func() time.Time
}

// NewManager builds a Manager with production defaults.
func NewManager(store TokenStore, lock Locker) *Manager {
	return &Manager{Store: store, Lock: lock, Refresh: RefreshAccessToken, Wait: 15 * time.Second, Poll: time.Second}
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) fresh(c Credentials, window time.Duration) bool {
	return m.now().Add(window).Before(time.Unix(c.ExpiresAt, 0))
}

// Credentials loads and validates the current set (fail-fast at startup).
func (m *Manager) Credentials(ctx context.Context) (*Credentials, error) {
	snap, err := m.Store.Load(ctx)
	if err != nil {
		return nil, err
	}
	if err := snap.Credentials.Validate(); err != nil {
		return nil, err
	}
	return &snap.Credentials, nil
}

// AccessToken returns a usable access token, refreshing in place when the
// current one has expired (or is within five minutes of it).
func (m *Manager) AccessToken(ctx context.Context) (string, error) {
	const window = 5 * time.Minute
	snap, err := m.Store.Load(ctx)
	if err != nil {
		return "", err
	}
	if err := snap.Credentials.Validate(); err != nil {
		return "", err
	}
	if m.fresh(snap.Credentials, window) {
		return snap.AccessToken, nil
	}

	if _, acquired, err := m.RefreshIfNeeded(ctx, window); err != nil {
		return "", err
	} else if !acquired {
		// Another process is rotating: wait for its result.
		deadline := m.now().Add(m.Wait)
		for m.now().Before(deadline) {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(m.Poll):
			}
			if snap, err = m.Store.Load(ctx); err == nil && m.fresh(snap.Credentials, window) {
				return snap.AccessToken, nil
			}
		}
		return "", errors.New("timed out waiting for another process to refresh the access token")
	}

	snap, err = m.Store.Load(ctx)
	if err != nil {
		return "", err
	}
	return snap.AccessToken, nil
}

// RefreshIfNeeded refreshes the token set when it expires within window.
// refreshed reports a Strava refresh happened; acquired reports whether this
// process held the rotation lock (false means someone else is rotating).
func (m *Manager) RefreshIfNeeded(ctx context.Context, window time.Duration) (refreshed, acquired bool, err error) {
	run := func() error {
		snap, err := m.Store.Load(ctx) // reload under the lock
		if err != nil {
			return err
		}
		if err := snap.Credentials.Validate(); err != nil {
			return err
		}
		if m.fresh(snap.Credentials, window) {
			return nil
		}

		tokens, err := m.Refresh(ctx, snap.ClientID, snap.ClientSecret, snap.RefreshToken)
		if err != nil {
			return err
		}
		refreshed = true

		// The new refresh token now exists only in memory: save it before
		// anything else, tolerating a concurrent write (e.g. `auth bootstrap`).
		for attempt := 1; ; attempt++ {
			err = m.Store.SaveTokens(ctx, snap, tokens)
			if err == nil {
				return nil
			}
			if !errors.Is(err, ErrConflict) || attempt >= 3 {
				return fmt.Errorf("%w: %v", ErrSaveFailed, err)
			}
			if snap, err = m.Store.Load(ctx); err != nil {
				return fmt.Errorf("%w: %v", ErrSaveFailed, err)
			}
			if snap.AccessToken == tokens.AccessToken {
				return nil // the same set landed already
			}
		}
	}

	if m.Lock == nil {
		return refreshed, true, run()
	}
	acquired, err = m.Lock(ctx, run)
	return refreshed, acquired, err
}
