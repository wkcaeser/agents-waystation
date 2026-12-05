package internal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testContentHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestLocalAssetStoreContentAddressedRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "assets")
	store, err := NewLocalAssetStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	data := []byte("waystation attachment bytes")
	hash := testContentHash(data)
	key, err := AssetStorageKey(hash)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.Put(ctx, key, bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	onDisk := filepath.Join(dir, filepath.FromSlash(key))
	got, err := os.ReadFile(onDisk)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("stored bytes = %q, want %q", got, data)
	}

	reader, err := store.Open(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("open object is not seekable: %v", err)
	}
	reopened, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(reopened, data) || !bytes.Equal(opened, data) {
		t.Fatalf("opened bytes = %q / %q, want %q", opened, reopened, data)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}

	// Re-putting identical content is a dedupe at the storage layer and must
	// not fail because the object already exists.
	if err := store.Put(ctx, key, bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatalf("deduplicated put: %v", err)
	}
	if err := store.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Open(ctx, key); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("open after delete error = %v, want os.ErrNotExist", err)
	}
	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("repeat delete: %v", err)
	}
}

func TestLocalAssetStoreRejectsUnsafeKeys(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "assets")
	store, err := NewLocalAssetStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()

	unsafe := []string{
		"",
		"../escape",
		"aa/../../escape",
		"aa/..",
		strings.Repeat("a", 2) + "/" + strings.Repeat("a", 64) + "/extra",
		"/" + strings.Repeat("a", 64),
		strings.Repeat("A", 2) + "/" + strings.Repeat("A", 64),
		"aa\\" + strings.Repeat("a", 64),
		"aa/" + strings.Repeat("a", 63),
		"aa/" + strings.Repeat("a", 65),
		"aa/" + strings.Repeat("g", 64),
		"aa/./" + strings.Repeat("a", 64),
	}
	for _, key := range unsafe {
		if err := ValidateAssetStorageKey(key); !errors.Is(err, ErrAssetKeyInvalid) {
			t.Fatalf("ValidateAssetStorageKey(%q) = %v, want ErrAssetKeyInvalid", key, err)
		}
		if err := store.Put(ctx, key, strings.NewReader("x"), 1); !errors.Is(err, ErrAssetKeyInvalid) {
			t.Fatalf("Put(%q) = %v, want ErrAssetKeyInvalid", key, err)
		}
		if _, err := store.Open(ctx, key); !errors.Is(err, ErrAssetKeyInvalid) {
			t.Fatalf("Open(%q) = %v, want ErrAssetKeyInvalid", key, err)
		}
		if err := store.Delete(ctx, key); !errors.Is(err, ErrAssetKeyInvalid) {
			t.Fatalf("Delete(%q) = %v, want ErrAssetKeyInvalid", key, err)
		}
	}
	if _, err := os.Stat(filepath.Join(base, "escape")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("traversal created a file outside the asset root: %v", err)
	}
}

func TestLocalAssetStoreRejectsSymlinkEscape(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "assets")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(outside, 0o750); err != nil {
		t.Fatal(err)
	}
	store, err := NewLocalAssetStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	sha := "aa" + strings.Repeat("0", 62)
	key := "aa/" + sha

	if err := os.Symlink(outside, filepath.Join(dir, "aa")); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, key, strings.NewReader("escape"), int64(len("escape"))); err == nil {
		t.Fatal("Put through a symlinked prefix directory must fail")
	}
	if _, err := os.Stat(filepath.Join(outside, sha)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("symlink escape wrote outside the asset root: %v", err)
	}

	if err := os.Remove(filepath.Join(dir, "aa")); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, key, strings.NewReader("safe"), int64(len("safe"))); err != nil {
		t.Fatal(err)
	}
	objectPath := filepath.Join(dir, "aa", sha)
	outsideFile := filepath.Join(outside, "evil")
	if err := os.WriteFile(outsideFile, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(objectPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, objectPath); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Open(ctx, key); err == nil {
		t.Fatal("Open of a symlinked object must fail")
	}
}

func TestLocalAssetStorePutRejectsSizeMismatch(t *testing.T) {
	store, err := NewLocalAssetStore(filepath.Join(t.TempDir(), "assets"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	key, err := AssetStorageKey(testContentHash([]byte("short")))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), key, strings.NewReader("short"), 10); err == nil {
		t.Fatal("Put with mismatched size must fail")
	}
	if _, err := store.Open(context.Background(), key); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed Put left an object behind: %v", err)
	}
}

func TestAssetStorageKeyRequiresLowercaseSHA256(t *testing.T) {
	if _, err := AssetStorageKey(strings.Repeat("A", 64)); !errors.Is(err, ErrAssetKeyInvalid) {
		t.Fatalf("uppercase hash error = %v", err)
	}
	key, err := AssetStorageKey(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	if key != "ab/"+strings.Repeat("ab", 32) {
		t.Fatalf("key = %q", key)
	}
}
