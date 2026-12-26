package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// DirStore keeps the credential set as one file per key in a directory. It is
// the local-development store (and what `auth bootstrap --out-dir` writes).
// Files win over the process environment, so a rotated token is never masked
// by a stale environment variable. Writes are atomic (temp file + rename).
type DirStore struct {
	dir string

	mu sync.Mutex // serializes CAS within a process
}

// NewDirStore returns a store rooted at dir.
func NewDirStore(dir string) *DirStore { return &DirStore{dir: dir} }

func (s *DirStore) read() (Credentials, error) {
	data := map[string]string{}
	for _, key := range []string{KeyClientID, KeyClientSecret, KeyAccessToken, KeyRefreshToken, KeyExpiresAt} {
		if b, err := os.ReadFile(filepath.Join(s.dir, key)); err == nil {
			data[key] = string(b)
		} else if v := os.Getenv(key); v != "" {
			data[key] = v
		}
	}
	return credentialsFromMap(data)
}

func version(c Credentials) string {
	sum := sha256.Sum256([]byte(c.AccessToken + "\x00" + c.RefreshToken + "\x00" + strconv.FormatInt(c.ExpiresAt, 10)))
	return hex.EncodeToString(sum[:8])
}

func (s *DirStore) Load(context.Context) (*Snapshot, error) {
	creds, err := s.read()
	if err != nil {
		return nil, err
	}
	return &Snapshot{Credentials: creds, Version: version(creds)}, nil
}

func (s *DirStore) SaveTokens(_ context.Context, expected *Snapshot, tokens *TokenResponse) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	current, err := s.read()
	if err != nil {
		return err
	}
	if version(current) != expected.Version {
		return ErrConflict
	}
	return WriteDir(s.dir, map[string]string{
		KeyAccessToken:  tokens.AccessToken,
		KeyRefreshToken: tokens.RefreshToken,
		KeyExpiresAt:    strconv.FormatInt(tokens.ExpiresAt, 10),
	})
}

// WriteDir atomically writes each key as a 0600 file in dir (created 0700).
func WriteDir(dir string, values map[string]string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating %s: %w", dir, err)
	}
	for key, value := range values {
		tmp, err := os.CreateTemp(dir, ".tmp-"+key+"-")
		if err != nil {
			return fmt.Errorf("writing %s: %w", key, err)
		}
		if _, err := tmp.WriteString(strings.TrimSpace(value)); err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
			return fmt.Errorf("writing %s: %w", key, err)
		}
		if err := tmp.Chmod(0o600); err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
			return fmt.Errorf("writing %s: %w", key, err)
		}
		if err := tmp.Close(); err != nil {
			os.Remove(tmp.Name())
			return fmt.Errorf("writing %s: %w", key, err)
		}
		if err := os.Rename(tmp.Name(), filepath.Join(dir, key)); err != nil {
			os.Remove(tmp.Name())
			return fmt.Errorf("writing %s: %w", key, err)
		}
	}
	return nil
}
