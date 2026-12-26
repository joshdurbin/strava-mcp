package cmd

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveSetting(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("STRAVA_MCP_SECRETS_DIR", dir)

	// Missing key -> not provided.
	if got := resolveSetting("STRAVA_ACCESS_TOKEN"); got != "" {
		t.Fatalf("missing key: got %q, want empty", got)
	}

	// Secret-file value, trimmed of trailing newline (Kubernetes projected
	// files may carry one).
	if err := os.WriteFile(filepath.Join(dir, "STRAVA_ACCESS_TOKEN"), []byte("abc123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := resolveSetting("STRAVA_ACCESS_TOKEN"); got != "abc123" {
		t.Fatalf("file value: got %q, want %q", got, "abc123")
	}

	// Environment variable wins over the file (local-dev override).
	t.Setenv("STRAVA_ACCESS_TOKEN", "envwins")
	if got := resolveSetting("STRAVA_ACCESS_TOKEN"); got != "envwins" {
		t.Fatalf("env precedence: got %q, want %q", got, "envwins")
	}
}
