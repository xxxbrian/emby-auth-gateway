package embyweb

import "sync"

// Injected-JS retention is bounded on both axes: a page load touches both
// injected assets, so a few hosts fit, and a rewritten body may expand well
// past its source, so the retained bytes are capped independently.
const (
	hostInjectCacheLimit = 32
	hostInjectCacheBytes = 4 << 20
)

// hostInjectAsset is one host's rewrite of one asset, valid for exactly one
// source version. version identifies the opened file's bytes, so a
// replacement that preserves size and mtime is still a miss.
type hostInjectAsset struct {
	version string
	body    []byte
	etag    string
}

// hostInjectCache memoises the serve-time placeholder rewrite and its ETag per
// (host, asset, source version). Both injected assets are no-cache and are
// therefore revalidated on every Emby Web load.
type hostInjectCache struct {
	mu      sync.Mutex
	entries map[hostInjectKey]hostInjectAsset
	bytes   int
}

type hostInjectKey struct{ host, asset string }

func newHostInjectCache() *hostInjectCache {
	return &hostInjectCache{entries: map[hostInjectKey]hostInjectAsset{}}
}

func (c *hostInjectCache) lookup(asset, host, version string) (hostInjectAsset, bool) {
	if c == nil {
		return hostInjectAsset{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[hostInjectKey{host: host, asset: asset}]
	if !ok || entry.version != version {
		return hostInjectAsset{}, false
	}
	return entry, true
}

// store retains one variant. A body that cannot fit the byte budget is not
// cached at all; the caller still serves it. Exceeding either bound drops the
// whole cache, since variants are cheap to rebuild.
func (c *hostInjectCache) store(asset, host, version string, body []byte, etag string) {
	if c == nil || len(body) > hostInjectCacheBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	key := hostInjectKey{host: host, asset: asset}
	if previous, ok := c.entries[key]; ok {
		c.bytes -= len(previous.body)
	}
	c.entries[key] = hostInjectAsset{version: version, body: body, etag: etag}
	c.bytes += len(body)
	if len(c.entries) > hostInjectCacheLimit || c.bytes > hostInjectCacheBytes {
		c.entries = map[hostInjectKey]hostInjectAsset{}
		c.bytes = 0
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

func (c *hostInjectCache) retained() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bytes
}
