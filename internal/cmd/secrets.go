package cmd

import (
	"os"
	"path/filepath"
	"strings"
)

// Secrets are delivered as read-only projected volume files
// (ADR 0004/0013): Kubernetes Secret keys are mounted one file per key
// under the secrets directory, and secret values are never passed via
// env interpolation, CLI flags, or log lines. For local development the
// process environment remains a supported fallback.

const (
	// envSecretsDir overrides the secrets directory; this variable is not
	// itself a secret.
	envSecretsDir = "STRAVA_MCP_SECRETS_DIR"

	// defaultSecretsDir matches the mount path used by the Helm chart
	// (see charts/strava-mcp/templates/_helpers.tpl).
	defaultSecretsDir = "/run/secrets"
)

// secretsDir returns the directory holding one file per secret key.
func secretsDir() string {
	if dir := os.Getenv(envSecretsDir); dir != "" {
		return dir
	}
	return defaultSecretsDir
}

// resolveSetting returns the value for a secret/setting key: the
// environment variable if set, otherwise the trimmed contents of
// <secrets dir>/<key> when that file exists. Empty string means
// "not provided". Callers must never log the returned value.
func resolveSetting(key string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	data, err := os.ReadFile(filepath.Join(secretsDir(), key))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}
