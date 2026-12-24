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
	"github.com/joshdurbin/strava-mcp/internal/store"
	"github.com/spf13/cobra"
)

// `strava-mcp auth bootstrap` is the workstation-only entry point for the
// interactive Strava OAuth browser flow (PLAN.md §3.1). The serve/worker
// paths never prompt and never open a browser; they consume the token set
// this command produces — either via the database (local dev) or via the
// pre-created Kubernetes auth Secret (cluster deployments).

var (
	kubeSecretName string
	kubeNamespace  string
	kubeContext    string
)

func authBootstrapCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "bootstrap",
		Short: "Run the Strava OAuth browser flow and store the resulting tokens (workstation-only)",
		Long: `Run the interactive browser-based Strava OAuth flow and persist the
resulting token set.

This is the only supported way to obtain the initial tokens: the
serve/worker paths are strictly non-interactive. Tokens are saved to the
configured database (local dev) and, with --kube-secret, patched into a
pre-created Kubernetes Secret via kubectl so server/worker deployments
can pick them up.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return AuthBootstrap(runtimeConfig())
		},
	}
	cmd.Flags().StringVar(&kubeSecretName, "kube-secret", "", "also patch this Kubernetes Secret's STRAVA_ACCESS_TOKEN/STRAVA_REFRESH_TOKEN/STRAVA_TOKEN_EXPIRES_AT keys via kubectl (merge patch; other keys untouched)")
	cmd.Flags().StringVar(&kubeNamespace, "kube-namespace", "default", "namespace of --kube-secret")
	cmd.Flags().StringVar(&kubeContext, "kube-context", "", "kubectl context to use (default: current context)")
	return cmd
}

// AuthBootstrap runs the OAuth browser flow and stores the resulting
// tokens in the configured database, optionally patching them into a
// pre-created Kubernetes auth Secret.
func AuthBootstrap(cfg *RuntimeConfig) error {
	ctx := context.Background()
	log := logging.Logger

	driver := envOrDefault("STRAVA_MCP_DATABASE_DRIVER", cfg.DBDriver)
	if driver == "" {
		driver = store.DriverSQLite
	}

	st, err := store.Open(ctx, store.Config{
		Driver:      driver,
		SQLitePath:  envOrDefault("STRAVA_MCP_DB_PATH", cfg.DBPath),
		DatabaseURL: envOrDefault("STRAVA_MCP_DATABASE_URL", cfg.DatabaseURL),
		Migrations:  true,
	})
	if err != nil {
		return fmt.Errorf("opening database: %w", err)
	}
	defer st.SQL.Close()

	storage := auth.NewStorage(st.Queries)

	clientConfig, err := bootstrapClientConfig(storage)
	if err != nil {
		return err
	}

	fmt.Println("\n=== Strava Authentication ===")
	fmt.Println("A browser window will open for you to authorize this application.")
	tokens, err := auth.Authenticate(ctx, clientConfig.ClientID, clientConfig.ClientSecret)
	if err != nil {
		return fmt.Errorf("OAuth flow failed: %w", err)
	}

	if err := storage.SaveFullConfig(clientConfig.ClientID, clientConfig.ClientSecret, tokens); err != nil {
		return fmt.Errorf("saving tokens: %w", err)
	}

	log.Info().
		Str("database_driver", driver).
		Str("expires_at", time.Unix(tokens.ExpiresAt, 0).Format(time.RFC3339)).
		Msg("authentication successful; tokens stored")
	fmt.Printf("\nAuthentication successful! Token expires: %s\n\n", time.Unix(tokens.ExpiresAt, 0).Format(time.RFC1123))

	if kubeSecretName != "" {
		if err := patchAuthSecret(tokens); err != nil {
			return err
		}
		log.Info().
			Str("secret", kubeSecretName).
			Str("namespace", kubeNamespace).
			Msg("patched Kubernetes auth Secret")
		fmt.Printf("Patched Secret %s/%s with the token set.\n", kubeNamespace, kubeSecretName)
	}
	return nil
}

// bootstrapClientConfig resolves Strava API client credentials from the
// environment or projected secret files, then the database, then prompts.
// Unlike the serve/worker paths, this command is a workstation dev tool,
// so interactive prompting is allowed here.
func bootstrapClientConfig(storage *auth.Storage) (*auth.ClientConfig, error) {
	if cc, err := clientConfigFromSecrets(); err == nil {
		return cc, nil
	}
	if cc, err := storage.LoadClientConfig(); err == nil && cc.ClientID != "" && cc.ClientSecret != "" {
		return cc, nil
	}

	fmt.Println("\n=== Strava API Credentials Required ===")
	fmt.Println("Get your API credentials from: https://www.strava.com/settings/api")
	fmt.Println()

	reader := bufio.NewReader(os.Stdin)

	fmt.Print("Enter your Client ID: ")
	clientID, err := reader.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("reading client ID: %w", err)
	}
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return nil, fmt.Errorf("client ID is required")
	}

	fmt.Print("Enter your Client Secret: ")
	clientSecret, err := reader.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("reading client secret: %w", err)
	}
	clientSecret = strings.TrimSpace(clientSecret)
	if clientSecret == "" {
		return nil, fmt.Errorf("client secret is required")
	}

	return &auth.ClientConfig{ClientID: clientID, ClientSecret: clientSecret}, nil
}

// patchAuthSecret writes the token triple into the pre-created auth Secret
// with a kubectl merge patch, leaving other keys (client credentials)
// untouched. The patch payload goes through a 0600 temp file passed via
// --patch-file so token values never appear in the process arguments.
func patchAuthSecret(tokens *auth.TokenResponse) error {
	patch := fmt.Sprintf(
		`{"data":{"STRAVA_ACCESS_TOKEN":%q,"STRAVA_REFRESH_TOKEN":%q,"STRAVA_TOKEN_EXPIRES_AT":%q}}`,
		base64.StdEncoding.EncodeToString([]byte(tokens.AccessToken)),
		base64.StdEncoding.EncodeToString([]byte(tokens.RefreshToken)),
		strconv.FormatInt(tokens.ExpiresAt, 10),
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