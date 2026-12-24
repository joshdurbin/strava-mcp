package temporal

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/kube"
)

// fakeSecretAPI is an in-memory Kubernetes Secret API for tests: it serves
// GET and JSON-Patch PATCH for one Secret and can be told to reject patches
// (simulating a failed test predicate) or to hold stale data.
type fakeSecretAPI struct {
	mu         sync.Mutex
	secret     *kube.Secret
	patchCalls int
	rejectPats int // number of upcoming patches to reject with 422
	// externalWrite, when set, mutates the stored Secret at the moment a
	// patch is rejected — simulating a concurrent writer landing its update
	// between our re-reads. Called with the lock held.
	externalWrite func(s *kube.Secret)
	patchBodies   [][]jsonPatchOp
	server        *httptest.Server
}

func newFakeSecretAPI(t *testing.T, secret *kube.Secret) *fakeSecretAPI {
	t.Helper()
	f := &fakeSecretAPI{secret: secret}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/namespaces/test/secrets/auth", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			writeSecretJSON(w, f.secret)
		case http.MethodPatch:
			f.patchCalls++
			var ops []jsonPatchOp
			if err := json.NewDecoder(r.Body).Decode(&ops); err != nil {
				http.Error(w, `{"message":"bad patch"}`, http.StatusBadRequest)
				return
			}
			f.patchBodies = append(f.patchBodies, ops)
			if f.rejectPats > 0 {
				f.rejectPats--
				if f.externalWrite != nil {
					f.externalWrite(f.secret)
				}
				w.WriteHeader(http.StatusUnprocessableEntity)
				fmt.Fprint(w, `{"message":"test predicate failed"}`)
				return
			}
			// Apply test ops, then add/replace ops (enough for this test).
			for _, op := range ops {
				if op.Op == "test" {
					current, ok := lookupPointer(f.secret, op.Path)
					if !ok || current != op.Value {
						w.WriteHeader(http.StatusUnprocessableEntity)
						fmt.Fprint(w, `{"message":"test predicate failed"}`)
						return
					}
					continue
				}
				if err := applyPatchOp(f.secret, op); err != nil {
					http.Error(w, `{"message":"`+err.Error()+`"}`, http.StatusUnprocessableEntity)
					return
				}
			}
			writeSecretJSON(w, f.secret)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func writeSecretJSON(w http.ResponseWriter, s *kube.Secret) {
	// data must be base64-encoded like the real API.
	encoded := map[string]string{}
	for k, v := range s.Data {
		encoded[k] = base64Encode(v)
	}
	resp := map[string]any{
		"metadata": map[string]any{"name": s.Name, "annotations": s.Annotations},
		"data":     encoded,
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// lookupPointer resolves the two pointers the rotator uses: the generation
// annotation and /data/<key>.
func lookupPointer(s *kube.Secret, pointer string) (string, bool) {
	if pointer == generationAnnotationPointer {
		v, ok := s.Annotations[TokenGenerationAnnotation]
		return v, ok
	}
	if len(pointer) > 6 && pointer[:6] == "/data/" {
		v, ok := s.Data[pointer[6:]]
		return v, ok
	}
	return "", false
}

func applyPatchOp(s *kube.Secret, op jsonPatchOp) error {
	switch op.Path {
	case "/data/" + secretKeyAccessToken, "/data/" + secretKeyRefreshToken, "/data/" + secretKeyExpiresAt:
		s.Data[op.Path[len("/data/"):]] = fmt.Sprint(op.Value)
		return nil
	case "/metadata/annotations":
		m, ok := op.Value.(map[string]any)
		if !ok {
			return fmt.Errorf("annotations value is not a map")
		}
		if s.Annotations == nil {
			s.Annotations = map[string]string{}
		}
		for k, v := range m {
			s.Annotations[k] = fmt.Sprint(v)
		}
		return nil
	case generationAnnotationPointer:
		if s.Annotations == nil {
			s.Annotations = map[string]string{}
		}
		s.Annotations[TokenGenerationAnnotation] = fmt.Sprint(op.Value)
		return nil
	}
	return fmt.Errorf("unsupported path %q", op.Path)
}

func base64Encode(s string) string {
	return base64.StdEncoding.EncodeToString([]byte(s))
}

// testKubeRuntime builds an Activities whose kube client talks to the fake
// API server, with a secrets dir under t.TempDir().
func testActivities(t *testing.T, f *fakeSecretAPI, secretsDir string, pollInterval, pollBudget time.Duration) *Activities {
	t.Helper()
	tokenDir := t.TempDir()
	tokenFile := filepath.Join(tokenDir, "token")
	if err := os.WriteFile(tokenFile, []byte("test-sa-token"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := kube.Config{
		APIServerURL: "https://kubernetes.invalid",
		TokenFile:    tokenFile,
		Namespace:    "test",
	}
	if f.server != nil {
		cfg.APIServerURL = f.server.URL
		cfg.HTTPClient = f.server.Client()
	}
	rt, err := kube.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	return NewActivities(ActivityDeps{
		NewKubeRuntime: func(kube.Config) (*kube.Runtime, error) { return rt, nil },
		SecretRotation: SecretRotationConfig{
			Enabled:      true,
			SecretName:   "auth",
			SecretsDir:   secretsDir,
			PollInterval: pollInterval,
			PollBudget:   pollBudget,
		},
	})
}

func TestBuildTokenPatchWithGeneration(t *testing.T) {
	patch, newGen, err := buildTokenPatch(
		map[string]string{TokenGenerationAnnotation: "3"},
		"at", "rt", 1700000000)
	if err != nil {
		t.Fatal(err)
	}
	if newGen != "4" {
		t.Errorf("newGeneration = %q, want 4", newGen)
	}

	var ops []jsonPatchOp
	if err := json.Unmarshal(patch, &ops); err != nil {
		t.Fatal(err)
	}
	if len(ops) != 5 {
		t.Fatalf("expected 5 ops, got %d: %s", len(ops), patch)
	}
	// First op is the test predicate on the generation annotation.
	if ops[0].Op != "test" || ops[0].Path != generationAnnotationPointer || ops[0].Value != "3" {
		t.Errorf("op[0] = %+v, want test predicate on generation 3", ops[0])
	}
	// Token keys are added (replace-if-present), generation is replaced last.
	if ops[1].Op != "add" || ops[1].Path != "/data/STRAVA_ACCESS_TOKEN" || ops[1].Value != "at" {
		t.Errorf("op[1] = %+v", ops[1])
	}
	if ops[2].Op != "add" || ops[2].Path != "/data/STRAVA_REFRESH_TOKEN" || ops[2].Value != "rt" {
		t.Errorf("op[2] = %+v", ops[2])
	}
	if ops[3].Op != "add" || ops[3].Path != "/data/STRAVA_TOKEN_EXPIRES_AT" || ops[3].Value != "1700000000" {
		t.Errorf("op[3] = %+v", ops[3])
	}
	if ops[4].Op != "replace" || ops[4].Value != "4" {
		t.Errorf("op[4] = %+v, want replace with generation 4", ops[4])
	}
}

func TestBuildTokenPatchWithoutGeneration(t *testing.T) {
	// Annotations map exists but predates the generation annotation.
	patch, newGen, err := buildTokenPatch(
		map[string]string{"other": "x"}, "at", "rt", 42)
	if err != nil {
		t.Fatal(err)
	}
	if newGen != "1" {
		t.Errorf("newGeneration = %q, want 1", newGen)
	}
	var ops []jsonPatchOp
	if err := json.Unmarshal(patch, &ops); err != nil {
		t.Fatal(err)
	}
	for _, op := range ops {
		if op.Op == "test" {
			t.Fatal("patch without a current generation must not contain a test op")
		}
	}
	last := ops[len(ops)-1]
	if last.Op != "add" || last.Path != generationAnnotationPointer || last.Value != "1" {
		t.Errorf("last op = %+v, want add of annotation 1", last)
	}
}

func TestBuildTokenPatchWithoutAnnotationsMap(t *testing.T) {
	// A nil annotations map means metadata.annotations is absent; the patch
	// must add the whole map in one op (RFC 6902 parent requirement).
	patch, newGen, err := buildTokenPatch(nil, "at", "rt", 42)
	if err != nil {
		t.Fatal(err)
	}
	if newGen != "1" {
		t.Errorf("newGeneration = %q, want 1", newGen)
	}
	var ops []jsonPatchOp
	if err := json.Unmarshal(patch, &ops); err != nil {
		t.Fatal(err)
	}
	if len(ops) != 4 {
		t.Fatalf("expected 4 ops, got %d: %s", len(ops), patch)
	}
	if ops[0].Op != "add" || ops[0].Path != "/metadata/annotations" {
		t.Fatalf("op[0] = %+v, want add of the annotations map", ops[0])
	}
	value, ok := ops[0].Value.(map[string]any)
	if !ok {
		t.Fatalf("op[0].Value = %#v, want a map", ops[0].Value)
	}
	if value[TokenGenerationAnnotation] != "1" {
		t.Errorf("annotations map = %+v, want generation 1", value)
	}
}

func TestBuildTokenPatchBadGeneration(t *testing.T) {
	if _, _, err := buildTokenPatch(
		map[string]string{TokenGenerationAnnotation: "not-a-number"}, "a", "r", 1); err == nil {
		t.Fatal("expected error for non-numeric generation")
	}
}

func TestRotateSecretHappyPath(t *testing.T) {
	secretsDir := t.TempDir()
	// The projected file must already carry the new token by the time we
	// poll (the fake API "projects" instantly in this test).
	if err := os.WriteFile(filepath.Join(secretsDir, secretKeyAccessToken), []byte("new-at\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	f := newFakeSecretAPI(t, &kube.Secret{
		Name:        "auth",
		Annotations: map[string]string{TokenGenerationAnnotation: "7"},
		Data: map[string]string{
			secretKeyAccessToken:  "old-at",
			secretKeyRefreshToken: "old-rt",
			secretKeyExpiresAt:    "1",
			"STRAVA_CLIENT_ID":    "keep-me",
		},
	})
	a := testActivities(t, f, secretsDir, time.Millisecond, 50*time.Millisecond)

	patched, pending, err := a.rotateSecret(context.Background(), "new-at", "new-rt", 1700000000)
	if err != nil {
		t.Fatal(err)
	}
	if !patched || pending != nil {
		t.Fatalf("patched=%v pending=%v, want true/nil", patched, pending)
	}
	if f.patchCalls != 1 {
		t.Fatalf("patchCalls = %d, want 1", f.patchCalls)
	}

	// The stored Secret carries the new tokens, the bumped generation, and
	// untouched client credentials.
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.secret.Data[secretKeyAccessToken] != "new-at" ||
		f.secret.Data[secretKeyRefreshToken] != "new-rt" ||
		f.secret.Data[secretKeyExpiresAt] != "1700000000" {
		t.Errorf("secret data not rotated: %+v", f.secret.Data)
	}
	if f.secret.Annotations[TokenGenerationAnnotation] != "8" {
		t.Errorf("generation = %q, want 8", f.secret.Annotations[TokenGenerationAnnotation])
	}
	if f.secret.Data["STRAVA_CLIENT_ID"] != "keep-me" {
		t.Errorf("client id clobbered: %q", f.secret.Data["STRAVA_CLIENT_ID"])
	}
}

func TestRotateSecretAlreadyReconciled(t *testing.T) {
	secretsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(secretsDir, secretKeyAccessToken), []byte("at"), 0o600); err != nil {
		t.Fatal(err)
	}

	f := newFakeSecretAPI(t, &kube.Secret{
		Name: "auth",
		Data: map[string]string{
			secretKeyAccessToken:  "at",
			secretKeyRefreshToken: "rt",
			secretKeyExpiresAt:    "99",
		},
	})
	a := testActivities(t, f, secretsDir, time.Millisecond, 50*time.Millisecond)

	patched, pending, err := a.rotateSecret(context.Background(), "at", "rt", 99)
	if err != nil {
		t.Fatal(err)
	}
	if !patched || pending != nil {
		t.Fatalf("patched=%v pending=%v, want true/nil", patched, pending)
	}
	if f.patchCalls != 0 {
		t.Errorf("patchCalls = %d, want 0 (Secret already matches)", f.patchCalls)
	}
}

func TestRotateSecretConflictRetriesThenDefers(t *testing.T) {
	secretsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(secretsDir, secretKeyAccessToken), []byte("at"), 0o600); err != nil {
		t.Fatal(err)
	}

	f := newFakeSecretAPI(t, &kube.Secret{
		Name:        "auth",
		Annotations: map[string]string{TokenGenerationAnnotation: "1"},
		Data: map[string]string{
			secretKeyAccessToken:  "other-at", // a concurrent writer keeps changing it
			secretKeyRefreshToken: "other-rt",
			secretKeyExpiresAt:    "2",
		},
	})
	f.rejectPats = 100 // every patch conflicts
	a := testActivities(t, f, secretsDir, time.Millisecond, 50*time.Millisecond)

	patched, pending, err := a.rotateSecret(context.Background(), "at", "rt", 99)
	if err != nil {
		t.Fatal(err)
	}
	if patched {
		t.Error("patched = true, want false")
	}
	if pending == nil {
		t.Fatal("pending = nil, want a typed deferral")
	}
	if pending.Wait != secretPatchDeferralWait {
		t.Errorf("pending.Wait = %s, want %s", pending.Wait, secretPatchDeferralWait)
	}
	if f.patchCalls != maxSecretPatchAttempts {
		t.Errorf("patchCalls = %d, want %d (retry once then defer)", f.patchCalls, maxSecretPatchAttempts)
	}
}

func TestRotateSecretConflictHealsAfterReread(t *testing.T) {
	secretsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(secretsDir, secretKeyAccessToken), []byte("at"), 0o600); err != nil {
		t.Fatal(err)
	}

	f := newFakeSecretAPI(t, &kube.Secret{
		Name:        "auth",
		Annotations: map[string]string{TokenGenerationAnnotation: "1"},
		Data: map[string]string{
			secretKeyAccessToken:  "other-at",
			secretKeyRefreshToken: "other-rt",
			secretKeyExpiresAt:    "2",
		},
	})
	// First patch conflicts; the external writer lands exactly the tokens
	// we want as the rejection happens, so the re-read reconciles without
	// a second patch.
	f.rejectPats = 1
	f.externalWrite = func(s *kube.Secret) {
		s.Data[secretKeyAccessToken] = "at"
		s.Data[secretKeyRefreshToken] = "rt"
		s.Data[secretKeyExpiresAt] = "99"
	}

	a := testActivities(t, f, secretsDir, time.Millisecond, 50*time.Millisecond)
	patched, pending, err := a.rotateSecret(context.Background(), "at", "rt", 99)
	if err != nil {
		t.Fatal(err)
	}
	if !patched || pending != nil {
		t.Fatalf("patched=%v pending=%v, want true/nil", patched, pending)
	}
	if f.patchCalls != 1 {
		t.Errorf("patchCalls = %d, want 1 (re-read reconciled, no second patch)", f.patchCalls)
	}
}

func TestRotateSecretMissingSecret(t *testing.T) {
	f := newFakeSecretAPI(t, nil)
	// Every request 404s: the Secret does not exist.
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})

	a := testActivities(t, f, t.TempDir(), time.Millisecond, 50*time.Millisecond)
	_, _, err := a.rotateSecret(context.Background(), "at", "rt", 1)
	if err == nil {
		t.Fatal("expected an error for a missing Secret")
	}
	if !errors.Is(err, kube.ErrNotFound) && !strings.Contains(err.Error(), "not found") {
		t.Errorf("err = %v, want ErrNotFound-wrapping error", err)
	}
}

func TestWaitForSecretProjectionTimeout(t *testing.T) {
	secretsDir := t.TempDir()
	// File exists but never matches.
	if err := os.WriteFile(filepath.Join(secretsDir, secretKeyAccessToken), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}

	a := testActivities(t, &fakeSecretAPI{secret: &kube.Secret{Name: "x"}}, secretsDir, time.Millisecond, 20*time.Millisecond)
	err := a.waitForSecretProjection(context.Background(), "fresh")
	if err == nil {
		t.Fatal("expected a timeout error")
	}
}

func TestWaitForSecretProjectionAppears(t *testing.T) {
	secretsDir := t.TempDir()
	path := filepath.Join(secretsDir, secretKeyAccessToken)

	a := testActivities(t, &fakeSecretAPI{secret: &kube.Secret{Name: "x"}}, secretsDir, time.Millisecond, 2*time.Second)

	go func() {
		time.Sleep(30 * time.Millisecond)
		_ = os.WriteFile(path, []byte("fresh-token\n"), 0o600)
	}()

	if err := a.waitForSecretProjection(context.Background(), "fresh-token"); err != nil {
		t.Fatal(err)
	}
}

func TestRotateSecretDisabledHasNoKubeClient(t *testing.T) {
	a := NewActivities(ActivityDeps{})
	_, err := a.kubeClient()
	if err == nil {
		t.Fatal("expected an error when rotation is disabled")
	}
}
