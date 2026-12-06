package transcode

import (
	"errors"
	"strings"

	"github.com/xxxbrian/emby-auth-gateway/internal/blobstore"
)

const maxCacheArtifacts = 16384

type catalog struct{ *blobstore.Store }
type cacheWriter struct{ *blobstore.Writer }

func openAudioCache(dir string, budget int64) (*catalog, error) {
	store, err := blobstore.New(blobstore.Config{
		Dir: dir, MarkerFile: ".gateway-audio-cache", MarkerContent: "gateway-audio-cache-v1\n",
		Subdir: "segments", BudgetBytes: budget, MaxEntries: maxCacheArtifacts,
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

// retirePrefix tolerates an unopened catalog, like stats, so observation-only
// managers retire without a store.
func (c *catalog) retirePrefix(prefix string) func() {
	if c == nil || c.Store == nil {
		return func() {}
	}
	return c.RetirePrefix(prefix)
}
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
