package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/joshdurbin/strava-mcp/internal/kube"
)

const (
	// TokenGenerationAnnotation is test-and-set on every token write. It only
	// changes when tokens change, so a mismatch means another writer got in
	// between our read and our patch.
	TokenGenerationAnnotation = "strava-mcp/token-generation"

	// generationAnnotationPointer is the JSON Pointer for the annotation
	// ("/" escaped as "~1" per RFC 6902).
	generationAnnotationPointer = "/metadata/annotations/strava-mcp~1token-generation"
)

// SecretAPI is the slice of kube.Runtime the store needs.
type SecretAPI interface {
	GetSecret(ctx context.Context, name string) (*kube.Secret, error)
	PatchSecret(ctx context.Context, name string, patch []byte) error
}

// KubeStore keeps the credential set in a pre-created Kubernetes Secret and
// rotates tokens with a generation-guarded JSON Patch. Reading goes through
// the API server, not a projected volume, so there is no kubelet sync lag.
type KubeStore struct {
	api  SecretAPI
	name string
}

// NewKubeStore returns a store for the named Secret.
func NewKubeStore(api SecretAPI, secretName string) *KubeStore {
	return &KubeStore{api: api, name: secretName}
}

func (s *KubeStore) Load(ctx context.Context) (*Snapshot, error) {
	secret, err := s.api.GetSecret(ctx, s.name)
	if err != nil {
		if errors.Is(err, kube.ErrNotFound) {
			return nil, fmt.Errorf("auth Secret %q not found (pre-create it; see the chart README): %w", s.name, err)
		}
		return nil, fmt.Errorf("reading auth Secret %q: %w", s.name, err)
	}
	creds, err := credentialsFromMap(secret.Data)
	if err != nil {
		return nil, err
	}
	return &Snapshot{
		Credentials:   creds,
		Version:       secret.Annotations[TokenGenerationAnnotation],
		noAnnotations: secret.Annotations == nil,
	}, nil
}

func (s *KubeStore) SaveTokens(ctx context.Context, expected *Snapshot, tokens *TokenResponse) error {
	patch, err := BuildTokenPatch(expected.Version, !expected.noAnnotations, tokens.AccessToken, tokens.RefreshToken, tokens.ExpiresAt)
	if err != nil {
		return err
	}
	if err := s.api.PatchSecret(ctx, s.name, patch); err != nil {
		if errors.Is(err, kube.ErrConflict) {
			return ErrConflict
		}
		return fmt.Errorf("patching auth Secret %q: %w", s.name, err)
	}
	return nil
}

type patchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

// BuildTokenPatch renders the RFC 6902 document that writes the token triple
// and bumps the generation annotation. Secret `data` values are base64 on the
// wire, so they are encoded here. With a known generation the patch opens with
// a test op (compare-and-swap); with none it adds the whole annotations map
// (the parent must exist before a member is added) and relies on the caller's
// single-rotator lock for exclusion.
//
// Token keys use "add" (replace-if-present) so a Secret missing a key is healed.
func BuildTokenPatch(currentGeneration string, hasAnnotations bool, accessToken, refreshToken string, expiresAt int64) ([]byte, error) {
	newGeneration := "1"
	ops := make([]patchOp, 0, 6)

	if currentGeneration != "" {
		n, err := strconv.ParseInt(currentGeneration, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parsing token generation %q: %w", currentGeneration, err)
		}
		newGeneration = strconv.FormatInt(n+1, 10)
		ops = append(ops, patchOp{Op: "test", Path: generationAnnotationPointer, Value: currentGeneration})
	}

	enc := func(v string) string { return base64.StdEncoding.EncodeToString([]byte(v)) }
	ops = append(ops,
		patchOp{Op: "add", Path: "/data/" + KeyAccessToken, Value: enc(accessToken)},
		patchOp{Op: "add", Path: "/data/" + KeyRefreshToken, Value: enc(refreshToken)},
		patchOp{Op: "add", Path: "/data/" + KeyExpiresAt, Value: enc(strconv.FormatInt(expiresAt, 10))},
	)

	switch {
	case currentGeneration != "":
		ops = append(ops, patchOp{Op: "replace", Path: generationAnnotationPointer, Value: newGeneration})
	case hasAnnotations:
		ops = append(ops, patchOp{Op: "add", Path: generationAnnotationPointer, Value: newGeneration})
	default:
		ops = append(ops, patchOp{Op: "add", Path: "/metadata/annotations",
			Value: map[string]string{TokenGenerationAnnotation: newGeneration}})
	}

	return json.Marshal(ops)
}
