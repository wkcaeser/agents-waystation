package internal

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ErrAssetKeyInvalid marks a storage key that is not a server-generated
// content-addressed key. Keys are never derived from user input.
var ErrAssetKeyInvalid = errors.New("invalid asset storage key")

var assetStorageKeyPattern = regexp.MustCompile(`^[0-9a-f]{2}/[0-9a-f]{64}$`)

// AssetStore is the storage boundary for attachment bytes. Keys are opaque to
// callers and always content-addressed; implementations must reject keys that
// could escape their root.
type AssetStore interface {
	Put(ctx context.Context, key string, r io.Reader, size int64) error
	Open(ctx context.Context, key string) (io.ReadSeekCloser, error)
	Delete(ctx context.Context, key string) error
}

// AssetStorageKey maps a lowercase SHA-256 hex digest to the only storage key
// layout v1 writes: "<first two hex chars>/<full digest>".
func AssetStorageKey(sha256Hex string) (string, error) {
	if len(sha256Hex) != 64 || strings.ToLower(sha256Hex) != sha256Hex {
		return "", fmt.Errorf("%w: sha256 must be 64 lowercase hex characters", ErrAssetKeyInvalid)
	}
	if _, err := hex.DecodeString(sha256Hex); err != nil {
		return "", fmt.Errorf("%w: sha256 is not hex", ErrAssetKeyInvalid)
	}
	return sha256Hex[:2] + "/" + sha256Hex, nil
}

// ValidateAssetStorageKey enforces the content-addressed layout. In
// particular it rejects any path separator beyond the single prefix slash,
// dot segments, empty names, and uppercase or non-hex bytes.
func ValidateAssetStorageKey(key string) error {
	if !assetStorageKeyPattern.MatchString(key) {
		return fmt.Errorf("%w: %q", ErrAssetKeyInvalid, key)
	}
	return nil
}

// LocalAssetStore stores attachments as regular files beneath a single root.
// os.Root provides openat-style containment on supported platforms, so a
// symlinked prefix or object cannot walk outside the configured directory.
type LocalAssetStore struct {
	dir  string
	root *os.Root
}

func NewLocalAssetStore(dir string) (*LocalAssetStore, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("asset storage directory must not be empty")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve asset directory: %w", err)
	}
	if err := os.MkdirAll(abs, 0o750); err != nil {
		return nil, fmt.Errorf("create asset directory: %w", err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, fmt.Errorf("stat asset directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("asset directory %q is not a directory", abs)
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, fmt.Errorf("open asset directory: %w", err)
	}
	store := &LocalAssetStore{dir: abs, root: root}
	// Probe with the same primitives Put uses so an unwritable/unavailable
	// volume is reported at startup instead of losing the first upload.
	probeName := ".probe-" + randomAssetSuffix()
	probe, err := store.root.OpenFile(probeName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("asset directory is not writable: %w", err)
	}
	closeErr := probe.Close()
	removeErr := store.root.Remove(probeName)
	if closeErr != nil || removeErr != nil {
		_ = store.Close()
		return nil, fmt.Errorf("asset directory probe failed: %w", errors.Join(closeErr, removeErr))
	}
	return store, nil
}

func (s *LocalAssetStore) Root() string { return s.dir }

func (s *LocalAssetStore) Close() error {
	if s == nil || s.root == nil {
		return nil
	}
	return s.root.Close()
}

func (s *LocalAssetStore) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	if err := ValidateAssetStorageKey(key); err != nil {
		return err
	}
	if size < 0 {
		return errors.New("asset size must not be negative")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	prefix := strings.SplitN(key, "/", 2)[0]
	if err := s.root.MkdirAll(prefix, 0o750); err != nil {
		return err
	}
	tempName := prefix + "/.upload-" + randomAssetSuffix()
	file, err := s.root.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	removeTemp := true
	defer func() {
		_ = file.Close()
		if removeTemp {
			_ = s.root.Remove(tempName)
		}
	}()

	written, err := io.Copy(file, io.LimitReader(contextReader{ctx: ctx, r: r}, size+1))
	if err != nil {
		return err
	}
	if written != size {
		return fmt.Errorf("asset stream length %d does not match declared size %d", written, size)
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := s.root.Rename(tempName, key); err != nil {
		return err
	}
	removeTemp = false
	return nil
}

func (s *LocalAssetStore) Open(ctx context.Context, key string) (io.ReadSeekCloser, error) {
	if err := ValidateAssetStorageKey(key); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, err := s.root.Lstat(key)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: object is not a regular file", ErrAssetKeyInvalid)
	}
	file, err := s.root.Open(key)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() {
		_ = file.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: object is not a regular file", ErrAssetKeyInvalid)
	}
	return file, nil
}

func (s *LocalAssetStore) Delete(ctx context.Context, key string) error {
	if err := ValidateAssetStorageKey(key); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.root.Remove(key); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Best effort: drop the now-empty prefix directory. Failure only means
	// another object still uses it.
	_ = s.root.Remove(strings.SplitN(key, "/", 2)[0])
	return nil
}

func randomAssetSuffix() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		// crypto/rand failure is unrecoverable for a server process; the
		// caller will surface the resulting storage error.
		return "fallback"
	}
	return hex.EncodeToString(raw[:])
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
