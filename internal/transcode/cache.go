package transcode

import (
	"errors"
	"os"
	"strings"

	"github.com/xxxbrian/emby-auth-gateway/internal/blobstore"
)

const maxCacheArtifacts = 16384

type catalog struct{ *blobstore.Store }
type cacheWriter struct{ *blobstore.Writer }

func openAudioCache(dir string, budget int64) (*catalog, error) {
	store, err := blobstore.New(blobstore.Config{
		Dir: dir, MarkerFile: ".gateway-audio-cache", MarkerContent: "gateway-audio-cache-v1\n",
		// The pre-P35 segments/ child is retired: new segments go to the marked
		// segments-v2 sibling, and its recognizable artifacts are removed here.
		Subdir: "segments-v2", BudgetBytes: budget, MaxEntries: maxCacheArtifacts,
		CleanupLegacyDir: "segments", CleanupLegacyEntry: isLegacySegment,
	})
	if err != nil {
		return nil, err
	}
	return &catalog{Store: store}, nil
}

func mapCacheError(err error) error {
	if errors.Is(err, blobstore.ErrCapacity) || errors.Is(err, blobstore.ErrStorage) || errors.Is(err, blobstore.ErrClosed) {
		return ErrCapacity
	}
	if errors.Is(err, blobstore.ErrNotFound) {
		return ErrNotFound
	}
	return err
}

func (c *catalog) protect(key string, delta int) { c.Protect(key, delta) }
func (c *catalog) has(key string) bool           { return c.Has(key) }
func (c *catalog) dropPrefix(prefix string)      { c.RetirePrefix(prefix)() }
func (c *catalog) store(key string, data []byte) error {
	return mapCacheError(c.Put(key, data))
}
func (c *catalog) open(key string) (*blobstore.Lease, error) {
	l, err := c.Open(key)
	if err != nil {
		return nil, ErrNotFound
	}
	return l, nil
}
func (c *catalog) begin(key string) (*cacheWriter, error) {
	w, err := c.Begin(key)
	if err != nil {
		return nil, mapCacheError(err)
	}
	return &cacheWriter{Writer: w}, nil
}
func (w *cacheWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	return n, mapCacheError(err)
}
func (w *cacheWriter) abort()                        { w.Abort() }
func (w *cacheWriter) commit(gate func() bool) error { return mapCacheError(w.Commit(gate)) }

func (c *catalog) stats() (used, reserved, pinned int64, hits, misses, evictions uint64) {
	if c == nil || c.Store == nil {
		return 0, 0, 0, 0, 0, 0
	}
	st := c.Stats()
	return st.Used, st.Reserved, st.Pinned, st.Hits, st.Misses, st.Evictions
}

func (c *catalog) sizesByJob() map[string]map[string]int64 {
	grouped := map[string]map[string]int64{}
	if c == nil || c.Store == nil {
		return grouped
	}
	c.VisitLive(func(key string, size int64) {
		if id, index, ok := strings.Cut(key, "/"); ok {
			if grouped[id] == nil {
				grouped[id] = map[string]int64{}
			}
			grouped[id][index] = size
		}
	})
	return grouped
}

// isLegacySegment recognizes the names the pre-v0.13.5 audio writer produced
// under GATEWAY_AUDIO_CACHE_DIR/segments: os.CreateTemp("part-") staging files
// and the part-*.m4s each commit renamed them to. The suffix is decimal.
func isLegacySegment(entry os.DirEntry) bool {
	name := entry.Name()
	if entry.IsDir() || !strings.HasPrefix(name, "part-") {
		return false
	}
	digits, ok := strings.CutSuffix(name, ".m4s")
	if !ok {
		digits = name
	}
	if digits = strings.TrimPrefix(digits, "part-"); digits == "" {
		return false
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
