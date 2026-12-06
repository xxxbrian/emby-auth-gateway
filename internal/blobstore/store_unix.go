//go:build unix

// Package blobstore manages a locked, gateway-owned cache directory with
// bounded LRU eviction, pinned leases, and lock-free filesystem I/O.
package blobstore

import (
	"container/list"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

const (
	subdirMarker = ".cache-data"
	cfgMarker    = "gateway-cache-data-v1\n"
)

var (
	ErrNotFound = errors.New("blob not found")
	ErrCapacity = errors.New("blob store capacity exhausted")
	ErrClosed   = errors.New("blob store closed")
	ErrStorage  = errors.New("blob store storage unavailable")
)

type Config struct {
	Dir, TempPrefix, MarkerFile, MarkerContent, Subdir string
	BudgetBytes                                        int64
	MaxEntries                                         int
	// CleanupLegacy removes recognized flat cache files of an earlier layout.
	CleanupLegacy func(name string) bool
	// CleanupLegacyDir and CleanupLegacyEntry retire a child directory of an
	// earlier layout. Only entries the layout's writer could have produced are
	// removed; the directory itself goes once it is empty.
	CleanupLegacyDir   string
	CleanupLegacyEntry func(entry os.DirEntry) bool
}

type Stats struct {
	Used, Reserved, Pinned  int64
	Hits, Misses, Evictions uint64
}

type entry struct {
	key, file string
	size      int64
	pins      int
	retired   bool
	lru       *list.Element
}

type unlinkTarget struct {
	file string
	size int64
}

// Store owns an isolated cache directory and its in-memory LRU catalog.
// Mutex mu protects metadata only; every filesystem call runs outside mu.
type Store struct {
	mu                                  sync.Mutex
	rootPath, subdir                    string
	root, data                          *os.Root
	lock                                *os.File
	temporary, owned, closed            bool
	closeOnce                           sync.Once
	closeErr                            error
	opWG                                sync.WaitGroup
	budget, used, reserved, pinnedBytes int64
	maxEntries                          int
	entries                             map[string]*entry
	protected                           map[string]int
	lru                                 list.List
	hits, misses, evictions             uint64
	nextSeq                             atomic.Uint64
}

// Lease is a pinned seekable handle to an immutable blob.
type Lease struct {
	*os.File
	Size  int64
	store *Store
	entry *entry
	once  sync.Once
	err   error
}

// Writer streams bytes into a quota-reserved file before publishing its key.
type Writer struct {
	store        *Store
	file         *os.File
	name, key    string
	bytes        int64
	closed, done bool
}

var _ io.ReadSeekCloser = (*Lease)(nil)

func validName(n string) bool {
	return n != "" && n != "." && n != ".." && !strings.ContainsAny(n, "/\\\x00")
}

func New(cfg Config) (*Store, error) {
	if cfg.BudgetBytes <= 0 || cfg.MaxEntries <= 0 || !validName(cfg.MarkerFile) || cfg.MarkerContent == "" || !validName(cfg.Subdir) || (cfg.Dir == "" && cfg.TempPrefix == "") {
		return nil, fmt.Errorf("invalid cache store configuration")
	}
	rootPath, temporary := cfg.Dir, cfg.Dir == ""
	var err error
	if temporary {
		rootPath, err = os.MkdirTemp("", cfg.TempPrefix)
	} else {
		err = os.MkdirAll(rootPath, 0700)
	}
	if err != nil {
		return nil, err
	}
	s := &Store{rootPath: rootPath, subdir: cfg.Subdir, temporary: temporary, budget: cfg.BudgetBytes, maxEntries: cfg.MaxEntries, entries: map[string]*entry{}, protected: map[string]int{}}
	fail := func(cause error) (*Store, error) { _ = s.closeDir(); return nil, cause }
	if st, e := os.Lstat(rootPath); e != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return fail(fmt.Errorf("cache path must be a dedicated directory, not a symlink"))
	}
	if s.root, err = os.OpenRoot(rootPath); err != nil {
		return fail(err)
	}
	if st, e := s.root.Lstat(".lock"); e == nil && !st.Mode().IsRegular() || e != nil && !errors.Is(e, os.ErrNotExist) {
		return fail(fmt.Errorf("cache lock file is invalid"))
	}
	if s.lock, err = s.root.OpenFile(".lock", os.O_CREATE|os.O_RDWR, 0600); err != nil {
		return fail(err)
	}
	if err = unix.Flock(int(s.lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fail(fmt.Errorf("cache directory is already in use: %w", err))
	}
	if err = verifyMarker(s.root, cfg); err != nil {
		return fail(err)
	}
	// Claim ownership after the data directory is proven ours, so a refused
	// foreign tree is never removed by closeDir.
	if err = resetSubdir(s.root, cfg.Subdir); err != nil {
		return fail(err)
	}
	s.owned = true
	if s.data, err = s.root.OpenRoot(cfg.Subdir); err != nil {
		return fail(err)
	}
	if err = s.data.WriteFile(subdirMarker, []byte(cfgMarker), 0600); err != nil {
		return fail(err)
	}
	return s, nil
}

func readDir(root *os.Root, n int) ([]os.DirEntry, error) {
	f, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(n)
	if errors.Is(err, io.EOF) {
		return entries, nil
	}
	return entries, err
}

func verifyMarker(root *os.Root, cfg Config) error {
	st, err := root.Lstat(cfg.MarkerFile)
	if errors.Is(err, os.ErrNotExist) {
		entries, e := readDir(root, 16)
		for _, entry := range entries {
			if entry.Name() != ".lock" {
				return fmt.Errorf("cache directory is not empty or gateway-owned")
			}
		}
		if e != nil {
			return e
		}
		return root.WriteFile(cfg.MarkerFile, []byte(cfg.MarkerContent), 0600)
	}
	if err != nil || !st.Mode().IsRegular() || st.Size() != int64(len(cfg.MarkerContent)) {
		return fmt.Errorf("cache ownership marker is invalid")
	}
	if content, e := root.ReadFile(cfg.MarkerFile); e != nil || string(content) != cfg.MarkerContent {
		return fmt.Errorf("cache ownership marker is invalid")
	}
	if cfg.CleanupLegacy != nil {
		entries, err := readDir(root, -1)
		for _, entry := range entries {
			if name := entry.Name(); name != ".lock" && name != cfg.MarkerFile && name != cfg.Subdir && cfg.CleanupLegacy(name) {
				if info, e := root.Lstat(name); e == nil && info.Mode().IsRegular() {
					_ = root.Remove(name)
				}
			}
		}
		if err != nil {
			return err
		}
	}
	cleanupLegacyDir(root, cfg)
	return nil
}

// cleanupLegacyDir removes recognized artifacts a previous layout left in one of
// its children. Only regular files that the layout's own writer could have
// produced go: links are never followed or removed, and anything unrecognized is
// left for an operator. This optional cleanup never fails startup, and the child
// itself only disappears once it is empty.
//
// Every operation is anchored to a descriptor rather than to the name: the child
// is opened with O_NOFOLLOW and scanned and unlinked through it, and it is
// removed from the parent only while it still is the directory that was scanned.
// An operator can rename entries at any time without taking the store lock.
func cleanupLegacyDir(root *os.Root, cfg Config) {
	if cfg.CleanupLegacyDir == "" || cfg.CleanupLegacyEntry == nil {
		return
	}
	parent, err := root.Open(".")
	if err != nil {
		return
	}
	defer func() { _ = parent.Close() }()
	// os.Root.OpenFile resolves its final component without honouring O_NOFOLLOW.
	fd, err := unix.Openat(int(parent.Fd()), cfg.CleanupLegacyDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	legacy := os.NewFile(uintptr(fd), cfg.CleanupLegacyDir)
	if legacy == nil {
		_ = unix.Close(fd)
		return
	}
	defer func() { _ = legacy.Close() }()
	entries, err := legacy.ReadDir(-1)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !cfg.CleanupLegacyEntry(entry) {
			continue
		}
		var st unix.Stat_t
		if unix.Fstatat(fd, entry.Name(), &st, unix.AT_SYMLINK_NOFOLLOW) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
			continue
		}
		_ = unix.Unlinkat(fd, entry.Name(), 0)
	}
	// A name that no longer resolves to the scanned directory holds someone
	// else's data, and AT_REMOVEDIR never unlinks a file or link in its place.
	var named, scanned unix.Stat_t
	if unix.Fstatat(int(parent.Fd()), cfg.CleanupLegacyDir, &named, unix.AT_SYMLINK_NOFOLLOW) != nil {
		return
	}
	if unix.Fstat(fd, &scanned) != nil || named.Dev != scanned.Dev || named.Ino != scanned.Ino {
		return
	}
	_ = unix.Unlinkat(int(parent.Fd()), cfg.CleanupLegacyDir, unix.AT_REMOVEDIR)
}

// resetSubdir recreates the store's data directory. Its data is disposable, but
// only a nested marker proves this directory is ours: an older layout used the
// same root for flat files, so an unmarked non-empty directory is refused rather
// than deleted.
func resetSubdir(root *os.Root, subdir string) error {
	if st, err := root.Lstat(subdir); errors.Is(err, os.ErrNotExist) {
		return root.Mkdir(subdir, 0700)
	} else if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("cache data directory is invalid")
	}
	nested, err := root.OpenRoot(subdir)
	if err != nil {
		return err
	}
	defer func() { _ = nested.Close() }()
	content, readErr := nested.ReadFile(subdirMarker)
	if readErr != nil || string(content) != cfgMarker {
		if entries, e := readDir(nested, 1); e != nil || len(entries) != 0 {
			return fmt.Errorf("cache data directory is not empty or gateway-owned")
		}
		return nil
	}
	if err = root.RemoveAll(subdir); err != nil {
		return err
	}
	return root.Mkdir(subdir, 0700)
}

func (s *Store) closeDir() error {
	var err error
	if s.data != nil {
		err = errors.Join(err, s.data.Close())
	}
	if s.root != nil {
		if s.owned {
			err = errors.Join(err, s.root.RemoveAll(s.subdir))
		}
		err = errors.Join(err, s.root.Close())
	}
	if s.temporary {
		err = errors.Join(err, os.RemoveAll(s.rootPath))
	}
	if s.lock != nil {
		err = errors.Join(err, s.lock.Close())
	}
	return err
}

func (s *Store) enterIO() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.opWG.Add(1)
	return true
}

func (s *Store) Has(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed && s.entries[key] != nil
}

// Protect adjusts a demand/grant protection count. Positive deltas may precede
// publication so they need no live entry, and callers must balance them. Use Pin
// when reuse requires the protection and the entry together.
func (s *Store) Protect(key string, delta int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if next := s.protected[key] + delta; next <= 0 {
		delete(s.protected, key)
	} else {
		s.protected[key] = next
	}
	if delta > 0 {
		if e := s.entries[key]; !s.closed && e != nil {
			s.lru.MoveToFront(e.lru)
		}
	}
}

// Pin protects a live entry for immediate reuse, or reports it is gone.
func (s *Store) Pin(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[key]
	if s.closed || e == nil {
		return false
	}
	s.protected[key]++
	s.lru.MoveToFront(e.lru)
	return true
}

func (s *Store) dropLocked(e *entry) {
	delete(s.entries, e.key)
	s.lru.Remove(e.lru)
	e.lru, e.retired = nil, true
}

func (s *Store) releasePin(e *entry) {
	s.mu.Lock()
	var target []unlinkTarget
	if e.pins--; e.pins == 0 {
		s.pinnedBytes -= e.size
		if e.retired {
			target = []unlinkTarget{{file: e.file, size: e.size}}
		}
	}
	s.mu.Unlock()
	_ = s.unlink(target)
}

func (l *Lease) Close() error {
	l.once.Do(func() { l.err = l.File.Close(); l.store.releasePin(l.entry) })
	return l.err
}

func (s *Store) Open(key string) (*Lease, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	e := s.entries[key]
	if e == nil {
		s.misses++
		s.mu.Unlock()
		return nil, ErrNotFound
	}
	if e.pins == 0 {
		s.pinnedBytes += e.size
	}
	e.pins++
	file, size := e.file, e.size
	s.opWG.Add(1)
	s.mu.Unlock()
	f, err := s.data.Open(file)
	s.opWG.Done()
	if err == nil {
		if st, eStat := f.Stat(); eStat != nil || !st.Mode().IsRegular() || st.Size() != size {
			_ = f.Close()
			err = ErrNotFound
		}
	}
	if err != nil {
		// A missing file is a stale entry, not a hit: retire it so callers
		// regenerate instead of retrying forever.
		s.Delete(key)
		s.releasePin(e)
		return nil, ErrNotFound
	}
	s.mu.Lock()
	if s.entries[key] == e {
		s.hits++
		s.lru.MoveToFront(e.lru)
	}
	s.mu.Unlock()
	return &Lease{File: f, Size: size, store: s, entry: e}, nil
}

func (s *Store) Begin(key string) (*Writer, error) {
	if !s.enterIO() {
		return nil, ErrClosed
	}
	name := fmt.Sprintf("b-%d", s.nextSeq.Add(1))
	f, err := s.data.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	s.opWG.Done()
	if err != nil {
		return nil, ErrStorage
	}
	return &Writer{store: s, file: f, name: name, key: key}, nil
}

func (w *Writer) closeFile() error {
	if w.closed {
		return nil
	}
	w.closed = true
	return w.file.Close()
}

func (w *Writer) Write(p []byte) (int, error) {
	if w.done || len(p) == 0 {
		if w.done {
			return 0, ErrStorage
		}
		return 0, nil
	}
	s, want := w.store, int64(len(p))
	s.mu.Lock()
	var victims []unlinkTarget
	var err error
	if s.closed {
		err = ErrClosed
	} else if v, ok := s.evictLocked(want, false); !ok {
		err = ErrCapacity
	} else {
		victims, s.reserved = v, s.reserved+want
	}
	s.mu.Unlock()
	if err != nil {
		return 0, err
	}
	if err := s.unlink(victims); err != nil {
		s.mu.Lock()
		s.reserved -= want
		s.mu.Unlock()
		return 0, err
	}
	n, err := w.file.Write(p)
	s.mu.Lock()
	s.reserved -= want - int64(n)
	w.bytes += int64(n)
	s.mu.Unlock()
	return n, err
}

func (w *Writer) Abort() {
	if w.done {
		return
	}
	w.done = true
	_ = w.closeFile()
	s, bytes := w.store, w.bytes
	w.bytes = 0
	s.mu.Lock()
	s.reserved -= bytes
	s.used += bytes
	s.mu.Unlock()
	_ = s.unlink([]unlinkTarget{{file: w.name, size: bytes}})
}

// Commit finalizes the file and publishes its key. gate runs under the lock
// immediately before publication; a false result keeps the object invisible and
// removes it. Filesystem work never runs while holding the lock.
func (w *Writer) Commit(gate func() bool) error {
	if w.done {
		return ErrStorage
	}
	if err := w.closeFile(); err != nil {
		w.Abort()
		return ErrStorage
	}
	s := w.store
	s.mu.Lock()
	var victims []unlinkTarget
	var err error
	if gate != nil && !gate() {
		err = ErrClosed
		s.mu.Unlock()
		w.Abort()
		return err
	}
	switch {
	case s.closed:
		err = ErrClosed
	case s.entries[w.key] != nil:
		// Another request published the same object; keep its entry.
		s.lru.MoveToFront(s.entries[w.key].lru)
		s.reserved -= w.bytes
		w.bytes = 0
	default:
		if v, ok := s.evictLocked(0, len(s.entries) >= s.maxEntries); !ok {
			err = ErrCapacity
		} else {
			e := &entry{key: w.key, file: w.name, size: w.bytes}
			e.lru = s.lru.PushFront(e)
			s.entries[w.key], victims = e, v
			s.reserved -= w.bytes
			s.used += w.bytes
			w.bytes, w.done = 0, true
		}
	}
	s.mu.Unlock()
	if !w.done {
		w.Abort()
		return err
	}
	_ = s.unlink(victims)
	return nil
}

func (s *Store) Put(key string, data []byte) error {
	if len(data) == 0 {
		return ErrCapacity
	}
	if s.Has(key) {
		return nil
	}
	w, err := s.Begin(key)
	if err != nil {
		return err
	}
	defer w.Abort()
	if _, err := w.Write(data); err != nil {
		return err
	}
	return w.Commit(nil)
}

func (s *Store) evictLocked(needBytes int64, needSlot bool) ([]unlinkTarget, bool) {
	if needBytes < 0 || needBytes > s.budget {
		return nil, false
	}
	var freed int64
	var pick []*entry
	count := len(s.entries)
	over := func() bool { return s.used-freed+s.reserved+needBytes > s.budget || needSlot && count >= s.maxEntries }
	for el := s.lru.Back(); el != nil && over(); el = el.Prev() {
		if e := el.Value.(*entry); e.pins == 0 && s.protected[e.key] == 0 {
			pick, freed, count = append(pick, e), freed+e.size, count-1
		}
	}
	if over() {
		return nil, false
	}
	targets := make([]unlinkTarget, 0, len(pick))
	for _, e := range pick {
		s.dropLocked(e)
		s.evictions++
		targets = append(targets, unlinkTarget{file: e.file, size: e.size})
	}
	return targets, true
}

// unlink removes retired files. Their bytes stay charged until removal succeeds;
// the syscalls run outside mu.
func (s *Store) unlink(targets []unlinkTarget) error {
	if len(targets) == 0 || !s.enterIO() {
		return nil
	}
	defer s.opWG.Done()
	var freed int64
	var failed bool
	for _, t := range targets {
		if err := s.data.Remove(t.file); err != nil && !errors.Is(err, os.ErrNotExist) {
			failed = true
			continue
		}
		freed += t.size
	}
	if freed > 0 {
		s.mu.Lock()
		s.used -= freed
		s.mu.Unlock()
	}
	if failed {
		return ErrStorage
	}
	return nil
}

// RetirePrefix removes matching entries without filesystem I/O; invoke the
// returned cleanup outside any outer lock to unlink unpinned files.
func (s *Store) RetirePrefix(prefix string) func() {
	return s.retire(func(k string) bool { return strings.HasPrefix(k, prefix) })
}

func (s *Store) Delete(key string) { s.retire(func(k string) bool { return k == key })() }

func (s *Store) retire(match func(string) bool) func() {
	s.mu.Lock()
	var targets []unlinkTarget
	for key, e := range s.entries {
		if !match(key) {
			continue
		}
		s.dropLocked(e)
		if e.pins == 0 {
			targets = append(targets, unlinkTarget{file: e.file, size: e.size})
		}
	}
	s.mu.Unlock()
	if len(targets) == 0 {
		return func() {}
	}
	var once sync.Once
	return func() { once.Do(func() { _ = s.unlink(targets) }) }
}

func (s *Store) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Stats{Used: s.used, Reserved: s.reserved, Pinned: s.pinnedBytes, Hits: s.hits, Misses: s.misses, Evictions: s.evictions}
}

func (s *Store) VisitLive(fn func(key string, size int64)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, e := range s.entries {
		fn(key, e.size)
	}
}

func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		s.opWG.Wait()
		s.closeErr = s.closeDir()
	})
	return s.closeErr
}
