package kube

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func newTestRuntime(t *testing.T, handler http.Handler) (*Runtime, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("sa-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	rt, err := New(Config{
		APIServerURL: server.URL,
		TokenFile:    tokenFile,
		Namespace:    "test-ns",
		HTTPClient:   server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return rt, server
}

func TestNewNotInCluster(t *testing.T) {
	_, err := New(Config{TokenFile: filepath.Join(t.TempDir(), "missing")})
	if !errors.Is(err, ErrNotInCluster) {
		t.Fatalf("err = %v, want ErrNotInCluster", err)
	}
}

func TestGetSecretDecodesBase64(t *testing.T) {
	var gotAuth string
	rt, _ := newTestRuntime(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/api/v1/namespaces/test-ns/secrets/auth" {
			http.NotFound(w, r)
			return
		}
		resp := map[string]any{
			"metadata": map[string]any{
				"name":        "auth",
				"annotations": map[string]string{"strava-mcp/token-generation": "3"},
			},
			"data": map[string]string{
				"STRAVA_ACCESS_TOKEN": base64.StdEncoding.EncodeToString([]byte("tok\n")),
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))

	secret, err := rt.GetSecret(context.Background(), "auth")
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer sa-token" {
		t.Errorf("Authorization = %q, want Bearer sa-token", gotAuth)
	}
	if secret.Annotations["strava-mcp/token-generation"] != "3" {
		t.Errorf("annotations = %+v", secret.Annotations)
	}
	if secret.Data["STRAVA_ACCESS_TOKEN"] != "tok\n" {
		t.Errorf("data = %+v, want decoded token with trailing newline", secret.Data)
	}
}

func TestGetSecretNotFound(t *testing.T) {
	rt, _ := newTestRuntime(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"secrets \"auth\" not found"}`))
	}))

	_, err := rt.GetSecret(context.Background(), "auth")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestPatchSecretConflictMapping(t *testing.T) {
	for _, code := range []int{http.StatusConflict, http.StatusUnprocessableEntity} {
		rt, _ := newTestRuntime(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Content-Type") != "application/json-patch+json" {
				t.Errorf("Content-Type = %q", r.Header.Get("Content-Type"))
			}
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"message":"test predicate failed"}`))
		}))

		err := rt.PatchSecret(context.Background(), "auth", []byte(`[]`))
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("code %d: err = %v, want ErrConflict", code, err)
		}
	}
}

func TestPatchSecretSuccess(t *testing.T) {
	var gotBody []byte
	rt, _ := newTestRuntime(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))

	patch := []byte(`[{"op":"add","path":"/data/X","value":"y"}]`)
	if err := rt.PatchSecret(context.Background(), "auth", patch); err != nil {
		t.Fatal(err)
	}
	if string(gotBody) != string(patch) {
		t.Errorf("body = %q, want %q", gotBody, patch)
	}
}

func TestAPIErrorMessage(t *testing.T) {
	rt, _ := newTestRuntime(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"secrets is forbidden"}`))
	}))

	_, err := rt.GetSecret(context.Background(), "auth")
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want *APIError", err)
	}
	if apiErr.StatusCode != http.StatusForbidden || apiErr.Message != "secrets is forbidden" {
		t.Errorf("apiErr = %+v", apiErr)
	}
}
