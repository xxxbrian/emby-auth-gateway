package blobstore

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testConfig(dir string) Config {
	return Config{Dir: dir, TempPrefix: "eag-blobstore-test-", MarkerFile: ".owner", MarkerContent: "test-cache-v1\n", Subdir: "blobs", BudgetBytes: 16, MaxEntries: 4}
}

func TestOwnershipLockForeignAndLegacyCleanup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s, err := New(testConfig(dir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(testConfig(dir)); err == nil {
		t.Fatal("duplicate lock succeeded")
	}
	_ = s.Close()
	// More entries than any single bounded listing returns, so the cleanup has to
	// scan the whole owned root rather than a first page of it.
	legacy := make([]string, 0, 40)
	for i := range 40 {
		name := fmt.Sprintf("legacy-%02d.vtt", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
		legacy = append(legacy, name)
	}
	cfg := testConfig(dir)
	cfg.CleanupLegacy = func(name string) bool { return strings.HasSuffix(name, ".vtt") }
	if s, err = New(cfg); err != nil {
		t.Fatal(err)
	}
	leftover, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range leftover {
		if strings.HasSuffix(entry.Name(), ".vtt") || len(leftover) != 3 {
			t.Fatalf("owned root after cleanup = %v, want .lock, .owner and blobs", leftover)
		}
	}
	for _, name := range legacy {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("legacy file remained: %v", err)
		}
	}
	_ = s.Close()

	foreign := t.TempDir()
	keep := filepath.Join(foreign, "unrelated")
	_ = os.WriteFile(keep, []byte("keep"), 0600)
	if bad, err := New(testConfig(foreign)); err == nil {
		_ = bad.Close()
		t.Fatal("foreign directory accepted")
	}
	if got, err := os.ReadFile(keep); err != nil || string(got) != "keep" {
		t.Fatalf("foreign file modified: %q %v", got, err)
	}
	link := filepath.Join(t.TempDir(), "link")
	_ = os.Symlink(t.TempDir(), link)
	if bad, err := New(testConfig(link)); err == nil {
		_ = bad.Close()
		t.Fatal("symlink accepted")
	}
	tmp, err := New(testConfig(""))
	if err != nil {
		t.Fatal(err)
	}
	tmpPath := tmp.rootPath
	if err := tmp.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tmpPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temp dir remained: %v", err)
	}
}

func TestLRUPinsProtectAndRetiredLeaseAccounting(t *testing.T) {
	t.Parallel()
	s, err := New(testConfig(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for k, v := range map[string]string{"a": "12345678", "b": "abcdefgh"} {
		if err := s.Put(k, []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	la, err := s.Open("a")
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := io.ReadAll(la); string(body) != "12345678" {
		t.Fatalf("open a = %q", body)
	}
	_ = la.Close()
	if err := s.Put("c", []byte("ijklmnop")); err != nil {
		t.Fatal(err)
	}
	if s.Has("b") || !s.Has("a") || !s.Has("c") {
		t.Fatalf("unexpected LRU state: a=%v b=%v c=%v", s.Has("a"), s.Has("b"), s.Has("c"))
	}
	if !s.Pin("a") {
		t.Fatal("pin a failed")
	}
	lc, err := s.Open("c")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put("d", []byte("x")); !errors.Is(err, ErrCapacity) {
		t.Fatalf("protected/pinned evicted: %v", err)
	}
	s.RetirePrefix("c")()
	if st := s.Stats(); st.Used != 16 || st.Pinned != 8 {
		t.Fatalf("retired lease stats = %+v", st)
	}
	_ = lc.Close()
	if st := s.Stats(); st.Used != 8 || st.Pinned != 0 {
		t.Fatalf("post-close stats = %+v", st)
	}
	s.Protect("a", -1)
	if err := s.Put("d", []byte("1234567890")); err != nil {
		t.Fatalf("unprotected entry not evicted: %v", err)
	}
}

func TestResetRefusesForeignDataDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "blobs"), 0700); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(dir, "blobs", "keep.txt")
	if err := os.WriteFile(keep, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if bad, err := New(testConfig(dir)); err == nil {
		_ = bad.Close()
		t.Fatal("non-empty data directory accepted")
	}
	if got, err := os.ReadFile(keep); err != nil || string(got) != "keep" {
		t.Fatalf("foreign file modified: %q %v", got, err)
	}
	// An owned leftover from a crash is reset, marker or not.
	if err := os.RemoveAll(filepath.Join(dir, "blobs")); err != nil {
		t.Fatal(err)
	}
	s, err := New(testConfig(dir))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Put("a", []byte("12345678")); err != nil {
		t.Fatal(err)
	}
	_ = s.data.Close()
	_ = s.lock.Close()
	_ = s.root.Close()
	next, err := New(testConfig(dir))
	if err != nil {
		t.Fatalf("owned data directory refused after a crash: %v", err)
	}
	_ = next.Close()
}

func TestUnreadableEntryIsRetiredAndRetiredBytesStayCharged(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := testConfig(dir)
	cfg.BudgetBytes = 8
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.Put("a", []byte("12345678")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "blobs", "b-1")); err != nil {
		t.Fatal(err)
	}
	if l, err := s.Open("a"); err == nil {
		_ = l.Close()
		t.Fatal("missing file still opened")
	}
	if s.Has("a") {
		t.Fatal("unreadable entry stayed cached")
	}
	if err := s.Put("a", []byte("12345678")); err != nil {
		t.Fatalf("recovery failed: %v", err)
	}
	// A retired object keeps its charge until unlink succeeds, so it cannot be
	// spent twice.
	cleanup := s.RetirePrefix("a")
	if err := s.Put("b", []byte("12345678")); !errors.Is(err, ErrCapacity) {
		t.Fatalf("pending unlink reused retired bytes: %v", err)
	}
	cleanup()
	if s.Pin("absent") {
		t.Fatal("pin of an absent key succeeded")
	}
	if err := s.Put("b", []byte("12345678")); err != nil {
		t.Fatalf("released bytes unusable: %v", err)
	}
}

func TestLegacyChildCleanupKeepsOperatorData(t *testing.T) {
	t.Parallel()
	cfg := testConfig(t.TempDir())
	cfg.CleanupLegacyDir = "blobs-old"
	cfg.CleanupLegacyEntry = func(entry os.DirEntry) bool { return strings.HasPrefix(entry.Name(), "part-") }
	owned := filepath.Join(cfg.Dir, cfg.CleanupLegacyDir)
	if err := os.WriteFile(filepath.Join(cfg.Dir, cfg.MarkerFile), []byte(cfg.MarkerContent), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"part-1", "part-2.m4s"} {
		_ = os.MkdirAll(owned, 0700)
		if err := os.WriteFile(filepath.Join(owned, name), []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(owned); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recognized legacy child remained: %v", err)
	}
	_ = s.Close()

	// Recognized files go even beside other content; unknown files and any link
	// that only looks like an artifact stay, and the child is kept because it is
	// not empty.
	if err = os.MkdirAll(owned, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	_ = os.WriteFile(target, []byte("target"), 0600)
	for _, name := range []string{"part-1", "notes.txt"} {
		_ = os.WriteFile(filepath.Join(owned, name), []byte("keep"), 0600)
	}
	if err = os.Symlink(target, filepath.Join(owned, "part-2")); err != nil {
		t.Fatal(err)
	}
	if s, err = New(cfg); err != nil {
		t.Fatalf("operator data refused startup: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(owned, "part-1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recognized file survived beside operator data: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(owned, "notes.txt")); err != nil || string(got) != "keep" {
		t.Fatalf("unknown file modified: %q %v", got, err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "target" {
		t.Fatalf("link target removed: %q %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(owned, "part-2")); err != nil {
		t.Fatalf("link removed: %v", err)
	}
	_ = s.Close()
}
