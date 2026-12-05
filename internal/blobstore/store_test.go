package blobstore

import (
	"errors"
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
	legacy := filepath.Join(dir, "legacy.vtt")
	if err := os.WriteFile(legacy, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(dir)
	cfg.CleanupLegacy = func(name string) bool { return strings.HasSuffix(name, ".vtt") }
	if s, err = New(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy file remained: %v", err)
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
		if err := s.Put(k, "vtt", []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	la, err := s.Open("a")
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := io.ReadAll(la); string(body) != "12345678" || la.Meta != "vtt" {
		t.Fatalf("open a = %q %q", body, la.Meta)
	}
	_ = la.Close()
	if err := s.Put("c", "ass", []byte("ijklmnop")); err != nil {
		t.Fatal(err)
	}
	if s.Has("b") || !s.Has("a") || !s.Has("c") {
		t.Fatalf("unexpected LRU state: a=%v b=%v c=%v", s.Has("a"), s.Has("b"), s.Has("c"))
	}
	if meta, ok := s.ProtectLive("a"); !ok || meta != "vtt" {
		t.Fatalf("ProtectLive a = %v %q", ok, meta)
	}
	lc, err := s.Open("c")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put("d", "vtt", []byte("x")); !errors.Is(err, ErrCapacity) {
		t.Fatalf("protected/pinned evicted: %v", err)
	}
	s.RetirePrefix("c")()
	if st := s.Stats(); st.Used != 16 || st.Pinned != 8 || st.Entries != 1 {
		t.Fatalf("retired lease stats = %+v", st)
	}
	_ = lc.Close()
	if st := s.Stats(); st.Used != 8 || st.Pinned != 0 {
		t.Fatalf("post-close stats = %+v", st)
	}
	s.Protect("a", -1)
	if err := s.Put("d", "vtt", []byte("1234567890")); err != nil {
		t.Fatalf("unprotected entry not evicted: %v", err)
	}
}
