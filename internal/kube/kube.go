// Package kube is a minimal in-cluster Kubernetes API client for the token
// rotation path (PLAN.md §4.3). It deliberately avoids client-go: the
// rotator only needs two endpoints against one pre-created Secret —
// GET (read the generation annotation + current token data) and
// JSON-Patch PATCH (test-and-set the rotated tokens) — so a ~200-line
// net/http client keeps the dependency footprint at zero. If the client's
// needs ever grow (watch, retries, auth refresh), revisit client-go then.
package kube

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	// DefaultAPIServerURL is the in-cluster API server DNS name.
	DefaultAPIServerURL = "https://kubernetes.default.svc"
	// DefaultTokenFile is the mounted ServiceAccount token path.
	DefaultTokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	// DefaultCAFile is the mounted cluster CA path.
	DefaultCAFile = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	// DefaultNamespaceFile is the mounted pod namespace path.
	DefaultNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

	// requestTimeout bounds every API call.
	requestTimeout = 10 * time.Second
)

var (
	// ErrNotInCluster indicates the ServiceAccount credentials are missing,
	// i.e. the process is not running inside a Kubernetes pod.
	ErrNotInCluster = errors.New("kubernetes service account credentials not found (not running in a cluster?)")

	// ErrNotFound indicates the requested Secret does not exist.
	ErrNotFound = errors.New("kubernetes resource not found")

	// ErrConflict indicates the API rejected a JSON Patch because a test
	// predicate did not match (HTTP 422) or the object changed underneath
	// us (HTTP 409). Callers should re-read and retry.
	ErrConflict = errors.New("kubernetes resource conflict (JSON Patch test predicate failed)")
)

// APIError reports a non-2xx response from the Kubernetes API.
type APIError struct {
	StatusCode int
	Status     string
	Message    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("kubernetes API %s: %s", e.Status, e.Message)
}

// Config configures a Runtime. Empty fields fall back to the in-cluster
// defaults; Namespace and HTTPClient exist for tests and explicit
// out-of-cluster use.
type Config struct {
	APIServerURL  string
	TokenFile     string
	CAFile        string
	NamespaceFile string

	// Namespace overrides reading the namespace from NamespaceFile.
	Namespace string

	// HTTPClient overrides the built transport (tests).
	HTTPClient *http.Client
}

// Runtime is an authenticated handle to one Kubernetes cluster.
type Runtime struct {
	apiServerURL string
	namespace    string
	token        string
	httpClient   *http.Client
}

// New loads the ServiceAccount credentials and returns a Runtime. It
// returns ErrNotInCluster when the token file is missing.
func New(cfg Config) (*Runtime, error) {
	if cfg.APIServerURL == "" {
		cfg.APIServerURL = DefaultAPIServerURL
	}
	if cfg.TokenFile == "" {
		cfg.TokenFile = DefaultTokenFile
	}
	if cfg.CAFile == "" {
		cfg.CAFile = DefaultCAFile
	}
	if cfg.NamespaceFile == "" {
		cfg.NamespaceFile = DefaultNamespaceFile
	}

	tokenBytes, err := os.ReadFile(cfg.TokenFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotInCluster
		}
		return nil, fmt.Errorf("reading service account token: %w", err)
	}

	namespace := cfg.Namespace
	if namespace == "" {
		nsBytes, err := os.ReadFile(cfg.NamespaceFile)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("%w: namespace not set and %s is missing", ErrNotInCluster, cfg.NamespaceFile)
			}
			return nil, fmt.Errorf("reading namespace: %w", err)
		}
		namespace = strings.TrimSpace(string(nsBytes))
	}
	if namespace == "" {
		return nil, fmt.Errorf("kubernetes namespace is empty")
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		transport := &http.Transport{}
		if caBytes, err := os.ReadFile(cfg.CAFile); err == nil {
			if tlsCfg, err := tlsConfigWithCA(caBytes); err == nil {
				transport.TLSClientConfig = tlsCfg
			}
		}
		httpClient = &http.Client{Timeout: requestTimeout, Transport: transport}
	}

	return &Runtime{
		apiServerURL: strings.TrimRight(cfg.APIServerURL, "/"),
		namespace:    namespace,
		token:        strings.TrimSpace(string(tokenBytes)),
		httpClient:   httpClient,
	}, nil
}

// Namespace returns the namespace the Runtime talks about.
func (r *Runtime) Namespace() string { return r.namespace }

// Secret is the subset of a Kubernetes Secret the rotator needs.
type Secret struct {
	Name        string
	Annotations map[string]string
	// Data holds the decoded (base64 -> string) Secret data entries.
	Data map[string]string
}

// GetSecret fetches a Secret from the runtime's namespace. A missing
// Secret surfaces as ErrNotFound.
func (r *Runtime) GetSecret(ctx context.Context, name string) (*Secret, error) {
	url := fmt.Sprintf("%s/api/v1/namespaces/%s/secrets/%s", r.apiServerURL, r.namespace, name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("building request: %w", err)
	}

	resp, err := r.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, apiErrorFrom(resp)
	}

	var doc struct {
		Metadata struct {
			Name        string            `json:"name"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Data map[string]string `json:"data"` // base64-encoded by the API
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return nil, fmt.Errorf("decoding Secret %q: %w", name, err)
	}

	secret := &Secret{
		Name:        doc.Metadata.Name,
		Annotations: doc.Metadata.Annotations,
		Data:        make(map[string]string, len(doc.Data)),
	}
	for key, encoded := range doc.Data {
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, fmt.Errorf("decoding Secret %q data key %q: %w", name, key, err)
		}
		secret.Data[key] = string(decoded)
	}
	if secret.Name == "" {
		secret.Name = name
	}
	return secret, nil
}

// PatchSecret applies an RFC 6902 JSON Patch document to a Secret.
// A failed test predicate (or a concurrent modification) surfaces as
// ErrConflict; callers re-read and retry.
func (r *Runtime) PatchSecret(ctx context.Context, name string, patch []byte) error {
	url := fmt.Sprintf("%s/api/v1/namespaces/%s/secrets/%s", r.apiServerURL, r.namespace, name)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, url, strings.NewReader(string(patch)))
	if err != nil {
		return fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json-patch+json")

	resp, err := r.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated:
		return nil
	case resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusUnprocessableEntity:
		return ErrConflict
	case resp.StatusCode >= 400:
		return apiErrorFrom(resp)
	default:
		return apiErrorFrom(resp)
	}
}

func (r *Runtime) do(req *http.Request) (*http.Response, error) {
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set("Accept", "application/json")
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("calling the Kubernetes API: %w", err)
	}
	return resp, nil
}

func tlsConfigWithCA(caPEM []byte) (*tls.Config, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("no certificates found in CA file")
	}
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, nil
}

func apiErrorFrom(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var status struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	message := strings.TrimSpace(string(body))
	if err := json.Unmarshal(body, &status); err == nil && status.Message != "" {
		message = status.Message
	}
	return &APIError{StatusCode: resp.StatusCode, Status: resp.Status, Message: message}
}
