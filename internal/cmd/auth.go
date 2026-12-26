package cmd

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/auth"
	"github.com/joshdurbin/strava-mcp/internal/logging"
	"github.com/spf13/cobra"
)

// `strava-mcp auth bootstrap` is the workstation-only entry point for the
// interactive Strava OAuth browser flow. The serve/worker paths never prompt
// and never open a browser. Credentials are written to exactly one place:
// the pre-created Kubernetes auth Secret (--kube-secret) or a local
// directory of key files (--out-dir); never to the database (ADR 0013).

var (
	kubeSecretName string
	kubeNamespace  string
	kubeContext    string
	outDir         string
)

func authBootstrapCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "bootstrap",
		Short: "Run the Strava OAuth browser flow and store the credentials (workstation-only)",
		Long: `Run the interactive browser-based Strava OAuth flow and store the resulting
credential set.

This is the only supported way to obtain the initial tokens: the
serve/worker paths are strictly non-interactive. Choose where the
credentials go:

  --kube-secret NAME   patch a pre-created Kubernetes Secret via kubectl
                       (client id/secret and the token triple; other keys untouched)
  --out-dir DIR        write one file per key into DIR (local development;
                       run the worker with STRAVA_MCP_SECRETS_DIR=DIR)`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return AuthBootstrap()
		},
	}
	cmd.Flags().StringVar(&kubeSecretName, "kube-secret", "", "patch this pre-created Kubernetes Secret via kubectl")
	cmd.Flags().StringVar(&kubeNamespace, "kube-namespace", "default", "namespace of --kube-secret")
	cmd.Flags().StringVar(&kubeContext, "kube-context", "", "kubectl context to use (default: current context)")
	cmd.Flags().StringVar(&outDir, "out-dir", "", "write credential files into this directory (local development)")
	return cmd
}

// AuthBootstrap runs the OAuth browser flow and stores the credential set.
func AuthBootstrap() error {
	if (kubeSecretName == "") == (outDir == "") {
		return fmt.Errorf("choose exactly one destination: --kube-secret NAME or --out-dir DIR")
	}
	ctx := context.Background()

	clientID, clientSecret, err := bootstrapClientCredentials()
	if err != nil {
		return err
	}

	fmt.Println("\n=== Strava Authentication ===")
	fmt.Println("A browser window will open for you to authorize this application.")
	tokens, err := auth.Authenticate(ctx, clientID, clientSecret)
	if err != nil {
		return fmt.Errorf("OAuth flow failed: %w", err)
	}

	if kubeSecretName != "" {
		if err := patchAuthSecret(clientID, clientSecret, tokens); err != nil {
			return err
		}
		fmt.Printf("Patched Secret %s/%s with the credential set.\n", kubeNamespace, kubeSecretName)
	} else {
		if err := auth.WriteDir(outDir, map[string]string{
			auth.KeyClientID:     clientID,
			auth.KeyClientSecret: clientSecret,
			auth.KeyAccessToken:  tokens.AccessToken,
			auth.KeyRefreshToken: tokens.RefreshToken,
			auth.KeyExpiresAt:    strconv.FormatInt(tokens.ExpiresAt, 10),
		}); err != nil {
			return err
		}
		fmt.Printf("Wrote credential files to %s (use STRAVA_MCP_SECRETS_DIR=%s).\n", outDir, outDir)
	}
	logging.Logger.Info().
		Str("expires_at", time.Unix(tokens.ExpiresAt, 0).Format(time.RFC3339)).
		Msg("authentication successful; credentials stored")
	fmt.Printf("Token expires: %s\n\n", time.Unix(tokens.ExpiresAt, 0).Format(time.RFC1123))
	return nil
}

// bootstrapClientCredentials resolves the Strava API client credentials from
// the environment or secret files, then prompts. Unlike serve/worker, this
// workstation tool may prompt.
func bootstrapClientCredentials() (string, string, error) {
	clientID := resolveSetting(auth.KeyClientID)
	clientSecret := resolveSetting(auth.KeyClientSecret)
	if clientID != "" && clientSecret != "" {
		return clientID, clientSecret, nil
	}

	fmt.Println("\n=== Strava API Credentials Required ===")
	fmt.Println("Get your API credentials from: https://www.strava.com/settings/api")
	fmt.Println()

	reader := bufio.NewReader(os.Stdin)
	prompt := func(label string) (string, error) {
		fmt.Print(label)
		v, err := reader.ReadString('\n')
		if err != nil {
			return "", fmt.Errorf("reading input: %w", err)
		}
		v = strings.TrimSpace(v)
		if v == "" {
			return "", fmt.Errorf("a value is required")
		}
		return v, nil
	}
	var err error
	if clientID, err = prompt("Enter your Client ID: "); err != nil {
		return "", "", err
	}
	if clientSecret, err = prompt("Enter your Client Secret: "); err != nil {
		return "", "", err
	}
	return clientID, clientSecret, nil
}

// patchAuthSecret writes the credential set into the pre-created Secret with
// a kubectl merge patch and resets the generation annotation so a concurrent
// rotator's compare-and-swap fails instead of overwriting these fresh tokens.
// Secret `data` values must be base64. The payload goes through a 0600 temp
// file (--patch-file) so secrets never appear in process arguments.
func patchAuthSecret(clientID, clientSecret string, tokens *auth.TokenResponse) error {
	enc := func(v string) string { return base64.StdEncoding.EncodeToString([]byte(v)) }
	patch := fmt.Sprintf(
		`{"metadata":{"annotations":{%q:%q}},"data":{%q:%q,%q:%q,%q:%q,%q:%q,%q:%q}}`,
		auth.TokenGenerationAnnotation, strconv.FormatInt(time.Now().UnixNano(), 10),
		auth.KeyClientID, enc(clientID),
		auth.KeyClientSecret, enc(clientSecret),
		auth.KeyAccessToken, enc(tokens.AccessToken),
		auth.KeyRefreshToken, enc(tokens.RefreshToken),
		auth.KeyExpiresAt, enc(strconv.FormatInt(tokens.ExpiresAt, 10)),
	)

	tmpDir, err := os.MkdirTemp("", "strava-auth-patch")
	if err != nil {
		return fmt.Errorf("creating temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	patchPath := filepath.Join(tmpDir, "patch.json")
	if err := os.WriteFile(patchPath, []byte(patch), 0o600); err != nil {
		return fmt.Errorf("writing patch file: %w", err)
	}

	args := []string{"-n", kubeNamespace, "patch", "secret", kubeSecretName, "--type", "merge", "--patch-file", patchPath}
	if kubeContext != "" {
		args = append([]string{"--context", kubeContext}, args...)
	}
	out, err := exec.Command("kubectl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("kubectl patch secret: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
