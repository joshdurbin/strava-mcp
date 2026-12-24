package temporal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/kube"
	"github.com/joshdurbin/strava-mcp/internal/logging"
)

// Token rotation against the pre-created auth Secret (PLAN.md §4.3):
//
//  1. The activity refreshes tokens with Strava and persists them to the
//     database (advisory-lock serialized; already implemented).
//  2. The same rotator then reconciles the projected auth Secret: it reads
//     the Secret's generation annotation, JSON-Patch tests that annotation,
//     replaces the three token keys, and bumps the generation. A failed
//     test predicate means a concurrent writer: re-read and retry once,
//     then defer (typed pending result) instead of failing.
//  3. Finally it waits for the kubelet to project the new tokens into the
//     pod's secrets directory (budget pinned per PLAN.md §3.4) before
//     reporting success — the worker must never come back up (and seed the
//     database from) a stale token Secret.
//
// Database first, Secret second, so the Secret can never run ahead of the
// canonical store; reconciliation on every run heals a Secret left behind
// by a crash between the two writes.

const (
	// TokenGenerationAnnotation is the annotation the rotator test-and-sets
	// on the auth Secret. It only changes when the rotator writes, so a
	// mismatch means another rotation happened since our read.
	TokenGenerationAnnotation = "strava-mcp/token-generation"

	// generationAnnotationPointer is the JSON Pointer for the generation
	// annotation ("/" escaped as "~1" per RFC 6902).
	generationAnnotationPointer = "/metadata/annotations/strava-mcp~1token-generation"

	// Projection budget (PLAN.md §3.4, pinned constants — the kubelet's
	// default Secret sync period is ~60s, so 150s covers two sync periods).
	ProjectionPollInterval = 5 * time.Second
	ProjectionPollBudget   = 150 * time.Second

	// maxSecretPatchAttempts implements "retry once, then defer" for
	// JSON Patch test-predicate conflicts (§4.3 step 4).
	maxSecretPatchAttempts = 2

	// secretPatchDeferralWait is how long the workflow sleeps before
	// re-attempting a Secret patch that keeps conflicting.
	secretPatchDeferralWait = 30 * time.Second
)

// Secret data keys, matching the chart's one-file-per-key projection and
// the bootstrap patch payload (internal/cmd/auth.go, secrets.go).
const (
	secretKeyAccessToken  = "STRAVA_ACCESS_TOKEN"
	secretKeyRefreshToken = "STRAVA_REFRESH_TOKEN"
	secretKeyExpiresAt    = "STRAVA_TOKEN_EXPIRES_AT"
)

// SecretRotationConfig configures the Secret side of token rotation. The
// zero value disables it (local development without Kubernetes).
type SecretRotationConfig struct {
	// Enabled turns Secret rotation on. Requires in-cluster ServiceAccount
	// credentials unless APIServerURL/namespace are provided explicitly.
	Enabled bool

	// SecretName is the auth Secret to rotate (env STRAVA_MCP_AUTH_SECRET).
	SecretName string

	// Namespace overrides the pod's ServiceAccount namespace file.
	Namespace string

	// APIServerURL overrides the in-cluster API server (testing).
	APIServerURL string

	// SecretsDir is the projected secrets directory holding
	// STRAVA_ACCESS_TOKEN et al. (PLAN.md §3.2), used for the projection
	// wait. Defaults to /run/secrets when empty.
	SecretsDir string

	// PollInterval/PollBudget override the projection budget (tests).
	PollInterval time.Duration
	PollBudget   time.Duration
}

func (c SecretRotationConfig) pollInterval() time.Duration {
	if c.PollInterval > 0 {
		return c.PollInterval
	}
	return ProjectionPollInterval
}

func (c SecretRotationConfig) pollBudget() time.Duration {
	if c.PollBudget > 0 {
		return c.PollBudget
	}
	return ProjectionPollBudget
}

func (c SecretRotationConfig) secretsDir() string {
	if c.SecretsDir != "" {
		return c.SecretsDir
	}
	return "/run/secrets"
}

// TokenRefreshResult is the success payload of RefreshTokenIfNeeded.
// Pending != nil is a typed deferred result (§4.2 machinery, reused): the
// workflow sleeps Wait and invokes the activity again; the activity is
// idempotent, so a re-run only finishes the unfinished step.
type TokenRefreshResult struct {
	// Refreshed reports whether new tokens were obtained from Strava this
	// run (false when the stored token was still fresh).
	Refreshed bool

	// SecretPatched reports whether the auth Secret now holds the current
	// database tokens (patched this run or already reconciled).
	SecretPatched bool

	// Pending requests a deferred re-run.
	Pending *RotationPending
}

// RotationPending defers the rest of token rotation: Wait says when to
// retry, Reason explains why (for logs and the run history).
type RotationPending struct {
	Wait   time.Duration
	Reason string
}

func (r TokenRefreshResult) String() string {
	parts := []string{}
	if r.Refreshed {
		parts = append(parts, "refreshed")
	}
	if r.SecretPatched {
		parts = append(parts, "secret-patched")
	}
	if r.Pending != nil {
		parts = append(parts, fmt.Sprintf("pending(%s, retry in %s)", r.Pending.Reason, r.Pending.Wait.Round(time.Second)))
	}
	if len(parts) == 0 {
		parts = append(parts, "no-op")
	}
	return strings.Join(parts, ", ")
}

// jsonPatchOp is one RFC 6902 operation.
type jsonPatchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

// buildTokenPatch renders the JSON Patch document that writes the token
// triple into the auth Secret and bumps the generation annotation. When the
// current generation is known the patch opens with a test op on the
// annotation (test-and-set per §4.3). When it is unknown (first rotation
// after bootstrap, or a Secret predating the annotation) the patch simply
// adds it — concurrent rotators are already serialized by the database
// advisory lock, so the uncovered add-only window is acceptable.
//
// If the Secret has no annotations map at all, the whole map is added in
// one op (RFC 6902 requires the parent of an added member to exist).
//
// Token keys use "add" (which replaces when present) so a Secret missing
// one of the keys is healed instead of failing the patch.
func buildTokenPatch(currentAnnotations map[string]string, accessToken, refreshToken string, expiresAt int64) ([]byte, string, error) {
	newGeneration := "1"
	ops := make([]jsonPatchOp, 0, 6)

	currentGeneration := currentAnnotations[TokenGenerationAnnotation]
	hasAnnotations := currentAnnotations != nil

	if currentGeneration != "" {
		genNum, err := strconv.Atoi(currentGeneration)
		if err != nil {
			return nil, "", fmt.Errorf("parsing token generation %q: %w", currentGeneration, err)
		}
		newGeneration = strconv.Itoa(genNum + 1)
		ops = append(ops, jsonPatchOp{
			Op:    "test",
			Path:  generationAnnotationPointer,
			Value: currentGeneration,
		})
	}

	if !hasAnnotations {
		// No annotations map yet: add it whole, including the generation.
		ops = append(ops, jsonPatchOp{
			Op:    "add",
			Path:  "/metadata/annotations",
			Value: map[string]string{TokenGenerationAnnotation: newGeneration},
		})
	}

	ops = append(ops,
		jsonPatchOp{Op: "add", Path: "/data/" + secretKeyAccessToken, Value: accessToken},
		jsonPatchOp{Op: "add", Path: "/data/" + secretKeyRefreshToken, Value: refreshToken},
		jsonPatchOp{Op: "add", Path: "/data/" + secretKeyExpiresAt, Value: strconv.FormatInt(expiresAt, 10)},
	)

	switch {
	case currentGeneration != "":
		ops = append(ops, jsonPatchOp{
			Op:    "replace",
			Path:  generationAnnotationPointer,
			Value: newGeneration,
		})
	case hasAnnotations:
		ops = append(ops, jsonPatchOp{
			Op:    "add",
			Path:  generationAnnotationPointer,
			Value: newGeneration,
		})
	}

	patch, err := json.Marshal(ops)
	if err != nil {
		return nil, "", fmt.Errorf("encoding token patch: %w", err)
	}
	return patch, newGeneration, nil
}

// secretDataMatches reports whether the Secret already carries exactly the
// given token set (any diff — including a stale generation after a manual
// bootstrap patch — means we still owe a patch).
func secretDataMatches(data map[string]string, accessToken, refreshToken string, expiresAt int64) bool {
	return data[secretKeyAccessToken] == accessToken &&
		data[secretKeyRefreshToken] == refreshToken &&
		data[secretKeyExpiresAt] == strconv.FormatInt(expiresAt, 10)
}

// rotateSecret reconciles the auth Secret with the given token set and
// waits for the projection. It returns whether the Secret matches and an
// optional typed deferral when the patch keeps conflicting or the projected
// file has not caught up within the budget.
func (a *Activities) rotateSecret(ctx context.Context, accessToken, refreshToken string, expiresAt int64) (patched bool, pending *RotationPending, err error) {
	cfg := a.deps.SecretRotation
	client, err := a.kubeClient()
	if err != nil {
		return false, nil, err
	}

	secret, err := client.GetSecret(ctx, cfg.SecretName)
	if err != nil {
		if errors.Is(err, kube.ErrNotFound) {
			return false, nil, fmt.Errorf("auth Secret %q not found in namespace %q (STRAVA_MCP_AUTH_SECRET misconfigured?): %w",
				cfg.SecretName, client.Namespace(), err)
		}
		return false, nil, fmt.Errorf("reading auth Secret %q: %w", cfg.SecretName, err)
	}

	patched = secretDataMatches(secret.Data, accessToken, refreshToken, expiresAt)
	if !patched {
		for attempt := 1; attempt <= maxSecretPatchAttempts && !patched; attempt++ {
			patch, newGeneration, err := buildTokenPatch(secret.Annotations, accessToken, refreshToken, expiresAt)
			if err != nil {
				return false, nil, err
			}
			perr := client.PatchSecret(ctx, cfg.SecretName, patch)
			switch {
			case perr == nil:
				patched = true
				logging.Logger.Info().
					Str("secret", cfg.SecretName).
					Str("generation", newGeneration).
					Int("attempt", attempt).
					Msg("rotated tokens in auth Secret")
			case errors.Is(perr, kube.ErrConflict):
				// Concurrent writer: re-read and retry once (§4.3 step 4).
				logging.Logger.Warn().
					Str("secret", cfg.SecretName).
					Int("attempt", attempt).
					Msg("auth Secret patch conflicted with a concurrent writer, re-reading")
				secret, err = client.GetSecret(ctx, cfg.SecretName)
				if err != nil {
					return false, nil, fmt.Errorf("re-reading auth Secret %q after conflict: %w", cfg.SecretName, err)
				}
				patched = secretDataMatches(secret.Data, accessToken, refreshToken, expiresAt)
			default:
				return false, nil, fmt.Errorf("patching auth Secret %q: %w", cfg.SecretName, perr)
			}
		}
	}

	if !patched {
		// Deferred, not failed: the workflow sleeps and re-runs; the
		// advisory lock keeps this rotator single, so a persistent conflict
		// points at an external writer (e.g. a bootstrap kubectl patch).
		return false, &RotationPending{
			Wait:   secretPatchDeferralWait,
			Reason: "auth Secret patch kept conflicting with a concurrent writer",
		}, nil
	}

	// Wait for the kubelet to project the new tokens into this pod before
	// declaring rotation complete (§3.4/§4.3 step 5): a worker restart seeds
	// the database from the projected files, so resuming on stale files
	// would resurrect a consumed refresh token.
	if err := a.waitForSecretProjection(ctx, accessToken); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			// Activity cancelled/timed out: surface it so Temporal can
			// retry, do not disguise it as a deferral.
			return false, nil, ctxErr
		}
		return true, &RotationPending{
			Wait:   cfg.pollInterval(),
			Reason: fmt.Sprintf("projected token file has not caught up: %v", err),
		}, nil
	}

	return patched, nil, nil
}

// waitForSecretProjection polls the projected STRAVA_ACCESS_TOKEN file
// until it matches want, within the §3.4 budget.
func (a *Activities) waitForSecretProjection(ctx context.Context, want string) error {
	cfg := a.deps.SecretRotation
	path := filepath.Join(cfg.secretsDir(), secretKeyAccessToken)
	interval := cfg.pollInterval()
	budget := cfg.pollBudget()
	deadline := time.Now().Add(budget)

	var lastErr error
	for {
		data, err := os.ReadFile(path)
		if err == nil && strings.TrimSpace(string(data)) == want {
			logging.Logger.Debug().Str("path", path).Msg("projected token file caught up")
			return nil
		}
		lastErr = err
		if err == nil {
			lastErr = fmt.Errorf("content mismatch")
		}

		if !time.Now().Before(deadline) {
			return fmt.Errorf("timed out after %s waiting for %s (%v)", budget.Round(time.Second), path, lastErr)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}
