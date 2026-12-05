package embyweb

import "sync"

// hostInjectCacheLimit bounds retained rewrites, one entry per (host, asset).
// A page load touches both injected assets, so a handful of live hosts plus
// stale entries fit comfortably.
const hostInjectCacheLimit = 32

// hostInjectAsset is one host's rewrite of one asset, valid for exactly one
// file version. Keying on size+mtime matches the invariant the static ETag
// already relies on, so a release update invalidates the rewrite instead of
// pinning it.
type hostInjectAsset struct {
	size  int64
	mtime int64
	body  []byte
	etag  string
}

// hostInjectCache memoises the serve-time placeholder rewrite and its ETag per
// (host, asset, file version). Both injected assets are no-cache and therefore
// revalidated on every Emby Web load.
type hostInjectCache struct {
	mu      sync.Mutex
	entries map[hostInjectKey]hostInjectAsset
}

type hostInjectKey struct{ host, asset string }

func newHostInjectCache() *hostInjectCache {
	return &hostInjectCache{entries: map[hostInjectKey]hostInjectAsset{}}
}

func (c *hostInjectCache) lookup(asset, host string, size, mtime int64) (hostInjectAsset, bool) {
	if c == nil {
		return hostInjectAsset{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[hostInjectKey{host: host, asset: asset}]
	if !ok || entry.size != size || entry.mtime != mtime {
		return hostInjectAsset{}, false
	}
	return entry, true
}

func (c *hostInjectCache) store(asset, host string, size, mtime int64, body []byte, etag string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[hostInjectKey{host: host, asset: asset}] = hostInjectAsset{size: size, mtime: mtime, body: body, etag: etag}
	if len(c.entries) > hostInjectCacheLimit {
		// Variants are cheap to rebuild; drop everything rather than track ages.
		c.entries = map[hostInjectKey]hostInjectAsset{}
	}
}

func (c *hostInjectCache) size() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

func injectCacheSize(s *Server) int {
	if s == nil {
		return 0
	}
	return s.injectCache.size()
}
