package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/kube"
)

// fakeSecret is an in-memory Secret API. Unlike a permissive fake it enforces
// the real server's rules that matter here: `data` values must be valid base64
// (a plaintext write is rejected, as Kubernetes does), JSON Patch test ops are
// evaluated, and a member cannot be added under a missing parent.
type fakeSecret struct {
	mu          sync.Mutex
	annotations map[string]string
	data        map[string]string // decoded values
	patches     int
	failPatches int // upcoming patches to fail with 500
}

func (f *fakeSecret) GetSecret(_ context.Context, name string) (*kube.Secret, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := map[string]string{}
	for k, v := range f.data {
		d[k] = v
	}
	var a map[string]string
	if f.annotations != nil {
		a = map[string]string{}
		for k, v := range f.annotations {
			a[k] = v
		}
	}
	return &kube.Secret{Name: name, Annotations: a, Data: d}, nil
}

func (f *fakeSecret) PatchSecret(_ context.Context, _ string, patch []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.patches++
	if f.failPatches > 0 {
		f.failPatches--
		return errors.New("api unavailable")
	}
	var ops []patchOp
	if err := json.Unmarshal(patch, &ops); err != nil {
		return err
	}
	// Validate everything first so a failed op leaves the Secret untouched.
	annotations := map[string]string{}
	hadAnnotations := f.annotations != nil
	for k, v := range f.annotations {
		annotations[k] = v
	}
	data := map[string]string{}
	for k, v := range f.data {
		data[k] = v
	}
	for _, op := range ops {
		switch {
		case op.Op == "test" && op.Path == generationAnnotationPointer:
			if annotations[TokenGenerationAnnotation] != op.Value {
				return kube.ErrConflict
			}
		case op.Path == "/metadata/annotations":
			m, _ := op.Value.(map[string]any)
			for k, v := range m {
				annotations[k] = fmt.Sprint(v)
			}
			hadAnnotations = true
		case op.Path == generationAnnotationPointer:
			if !hadAnnotations {
				return errors.New("parent /metadata/annotations does not exist")
			}
			annotations[TokenGenerationAnnotation] = fmt.Sprint(op.Value)
		case len(op.Path) > 6 && op.Path[:6] == "/data/":
			decoded, err := base64.StdEncoding.DecodeString(fmt.Sprint(op.Value))
			if err != nil {
				return fmt.Errorf("illegal base64 data in %s: %w", op.Path, err)
			}
			data[op.Path[6:]] = string(decoded)
		default:
			return fmt.Errorf("unsupported op %v", op)
		}
	}
	f.annotations, f.data = annotations, data
	return nil
}

func fullSecret(gen string, expires int64) *fakeSecret {
	f := &fakeSecret{data: map[string]string{
		KeyClientID: "cid", KeyClientSecret: "csec",
		KeyAccessToken: "old-access", KeyRefreshToken: "old-refresh",
		KeyExpiresAt: strconv.FormatInt(expires, 10),
	}}
	if gen != "" {
		f.annotations = map[string]string{TokenGenerationAnnotation: gen}
	}
	return f
}

func TestKubeStoreRoundTripWritesBase64AndBumpsGeneration(t *testing.T) {
	api := fullSecret("7", 1000)
	store := NewKubeStore(api, "auth")
	ctx := context.Background()

	snap, err := store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Version != "7" || snap.AccessToken != "old-access" || snap.ExpiresAt != 1000 {
		t.Fatalf("unexpected snapshot %+v", snap)
	}
	if err := store.SaveTokens(ctx, snap, &TokenResponse{AccessToken: "new-access", RefreshToken: "new-refresh", ExpiresAt: 2000}); err != nil {
		t.Fatal(err)
	}
	if api.data[KeyAccessToken] != "new-access" || api.data[KeyRefreshToken] != "new-refresh" || api.data[KeyExpiresAt] != "2000" {
		t.Fatalf("tokens not stored: %v", api.data)
	}
	if api.data[KeyClientID] != "cid" || api.data[KeyClientSecret] != "csec" {
		t.Fatal("client credentials must be left untouched")
	}
	if api.annotations[TokenGenerationAnnotation] != "8" {
		t.Fatalf("generation = %q, want 8", api.annotations[TokenGenerationAnnotation])
	}
}

func TestKubeStoreStaleVersionConflicts(t *testing.T) {
	api := fullSecret("7", 1000)
	store := NewKubeStore(api, "auth")
	ctx := context.Background()
	snap, _ := store.Load(ctx)
	api.annotations[TokenGenerationAnnotation] = "8" // a concurrent writer got in

	err := store.SaveTokens(ctx, snap, &TokenResponse{AccessToken: "x", RefreshToken: "y", ExpiresAt: 1})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if api.data[KeyAccessToken] != "old-access" {
		t.Fatal("a conflicting save must not change the Secret")
	}
}

func TestKubeStoreFirstWriteWithoutAnnotations(t *testing.T) {
	for name, api := range map[string]*fakeSecret{
		"no annotations map": fullSecret("", 1000),
		"annotations, no gen": func() *fakeSecret {
			f := fullSecret("", 1000)
			f.annotations = map[string]string{"other": "x"}
			return f
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			store := NewKubeStore(api, "auth")
			ctx := context.Background()
			snap, _ := store.Load(ctx)
			if err := store.SaveTokens(ctx, snap, &TokenResponse{AccessToken: "a", RefreshToken: "r", ExpiresAt: 5}); err != nil {
				t.Fatal(err)
			}
			if api.annotations[TokenGenerationAnnotation] != "1" || api.data[KeyAccessToken] != "a" {
				t.Fatalf("not written: %v %v", api.annotations, api.data)
			}
		})
	}
}

type missingSecret struct{ SecretAPI }

func (missingSecret) GetSecret(context.Context, string) (*kube.Secret, error) {
	return nil, kube.ErrNotFound
}

func TestKubeStoreMissingSecretIsActionable(t *testing.T) {
	_, err := NewKubeStore(missingSecret{}, "auth").Load(context.Background())
	if !errors.Is(err, kube.ErrNotFound) || !strings.Contains(err.Error(), "pre-create") {
		t.Fatalf("err = %v, want ErrNotFound with a pre-create hint", err)
	}
}

func TestCredentialsValidate(t *testing.T) {
	if err := (Credentials{}).Validate(); !errors.Is(err, ErrNotAuthenticated) {
		t.Fatalf("err = %v", err)
	}
	ok := Credentials{ClientID: "a", ClientSecret: "b", AccessToken: "c", RefreshToken: "d", ExpiresAt: 1}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestDirStoreRoundTripAndConflict(t *testing.T) {
	dir := t.TempDir()
	if err := WriteDir(dir, map[string]string{
		KeyClientID: "cid", KeyClientSecret: "csec", KeyAccessToken: "a1", KeyRefreshToken: "r1", KeyExpiresAt: "100",
	}); err != nil {
		t.Fatal(err)
	}
	store := NewDirStore(dir)
	ctx := context.Background()
	snap, err := store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveTokens(ctx, snap, &TokenResponse{AccessToken: "a2", RefreshToken: "r2", ExpiresAt: 200}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, KeyAccessToken)); string(b) != "a2" {
		t.Fatalf("file = %q", b)
	}
	info, _ := os.Stat(filepath.Join(dir, KeyAccessToken))
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
	}
	// The pre-write snapshot is now stale.
	if err := store.SaveTokens(ctx, snap, &TokenResponse{AccessToken: "a3", RefreshToken: "r3", ExpiresAt: 300}); !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
}

func TestDirStoreFilesBeatEnvironment(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(KeyAccessToken, "stale-env")
	WriteDir(dir, map[string]string{KeyClientID: "c", KeyClientSecret: "s", KeyAccessToken: "file", KeyRefreshToken: "r", KeyExpiresAt: "1"})
	snap, err := NewDirStore(dir).Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.AccessToken != "file" {
		t.Fatalf("access token = %q; a rotated file must win over a stale env var", snap.AccessToken)
	}
}

// --- Manager ---

type counters struct{ refreshes int }

func newManager(store TokenStore, refresh func(c *counters, refreshToken string) (*TokenResponse, error), now time.Time) (*Manager, *counters) {
	c := &counters{}
	m := NewManager(store, nil)
	m.Now = func() time.Time { return now }
	m.Poll = time.Millisecond
	m.Wait = 50 * time.Millisecond
	m.Refresh = func(_ context.Context, _, _, rt string) (*TokenResponse, error) {
		c.refreshes++
		return refresh(c, rt)
	}
	return m, c
}

func okRefresh(_ *counters, rt string) (*TokenResponse, error) {
	return &TokenResponse{AccessToken: "fresh-access", RefreshToken: "fresh-refresh", ExpiresAt: 99999}, nil
}

func TestManagerFreshTokenIsNotRefreshed(t *testing.T) {
	now := time.Unix(1000, 0)
	api := fullSecret("1", 1000+3600)
	m, c := newManager(NewKubeStore(api, "a"), okRefresh, now)
	tok, err := m.AccessToken(context.Background())
	if err != nil || tok != "old-access" || c.refreshes != 0 {
		t.Fatalf("tok=%q err=%v refreshes=%d", tok, err, c.refreshes)
	}
}

func TestManagerRefreshesExpiredTokenAndStoresIt(t *testing.T) {
	now := time.Unix(5000, 0)
	api := fullSecret("1", 1000) // long expired
	m, c := newManager(NewKubeStore(api, "a"), okRefresh, now)
	tok, err := m.AccessToken(context.Background())
	if err != nil || tok != "fresh-access" || c.refreshes != 1 {
		t.Fatalf("tok=%q err=%v refreshes=%d", tok, err, c.refreshes)
	}
	if api.data[KeyRefreshToken] != "fresh-refresh" {
		t.Fatal("rotated refresh token must be stored")
	}
}

// If another writer (e.g. bootstrap) lands between our load and save, we
// reload and still finish with exactly one stored set.
func TestManagerRetriesSaveAfterConflict(t *testing.T) {
	now := time.Unix(5000, 0)
	api := fullSecret("1", 1000)
	store := NewKubeStore(api, "a")
	m, _ := newManager(store, func(c *counters, rt string) (*TokenResponse, error) {
		api.annotations[TokenGenerationAnnotation] = "2" // concurrent write during refresh
		return okRefresh(c, rt)
	}, now)
	refreshed, acquired, err := m.RefreshIfNeeded(context.Background(), 5*time.Minute)
	if err != nil || !refreshed || !acquired {
		t.Fatalf("refreshed=%v acquired=%v err=%v", refreshed, acquired, err)
	}
	if api.data[KeyAccessToken] != "fresh-access" {
		t.Fatal("tokens not stored after conflict retry")
	}
}

func TestManagerSaveFailureIsReportedAsErrSaveFailed(t *testing.T) {
	now := time.Unix(5000, 0)
	api := fullSecret("1", 1000)
	api.failPatches = 5
	m, c := newManager(NewKubeStore(api, "a"), okRefresh, now)
	_, _, err := m.RefreshIfNeeded(context.Background(), 5*time.Minute)
	if !errors.Is(err, ErrSaveFailed) || c.refreshes != 1 {
		t.Fatalf("err=%v refreshes=%d", err, c.refreshes)
	}
}

func TestManagerRefreshErrorIsPropagatedUnwrappedForClassification(t *testing.T) {
	now := time.Unix(5000, 0)
	sentinel := errors.New("strava said no")
	m, _ := newManager(NewKubeStore(fullSecret("1", 1000), "a"), func(*counters, string) (*TokenResponse, error) { return nil, sentinel }, now)
	if _, _, err := m.RefreshIfNeeded(context.Background(), 5*time.Minute); !errors.Is(err, sentinel) || errors.Is(err, ErrSaveFailed) {
		t.Fatalf("err = %v", err)
	}
}

// Without the lock, a waiter reloads until the rotator's result appears.
func TestManagerWaitsForOtherRotator(t *testing.T) {
	now := time.Unix(5000, 0)
	api := fullSecret("1", 1000)
	m, c := newManager(NewKubeStore(api, "a"), okRefresh, now)
	m.Lock = func(ctx context.Context, fn func() error) (bool, error) {
		// Another process holds the lock; it finishes shortly after.
		go func() {
			time.Sleep(5 * time.Millisecond)
			api.mu.Lock()
			api.data[KeyAccessToken] = "rotated-by-other"
			api.data[KeyExpiresAt] = "99999"
			api.mu.Unlock()
		}()
		return false, nil
	}
	tok, err := m.AccessToken(context.Background())
	if err != nil || tok != "rotated-by-other" || c.refreshes != 0 {
		t.Fatalf("tok=%q err=%v refreshes=%d", tok, err, c.refreshes)
	}
}

func TestBuildTokenPatchRejectsBadGeneration(t *testing.T) {
	if _, err := BuildTokenPatch("not-a-number", true, "a", "b", 1); err == nil {
		t.Fatal("expected error")
	}
}
