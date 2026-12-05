package gateway

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	nextUpFetchConcurrency = 4
	nextUpEpisodeCacheTTL  = 30 * time.Second
	nextUpCacheEntries     = 64
	nextUpCacheListLimit   = 256
)

type nextUpEpisodeList struct {
	items           []map[string]any
	upstream        upstreamRequestSnapshot
	complete        bool
	learnChildCount bool
}

type nextUpEpisodeKey struct {
	sourceID, generationID, endpointKey, baseURL, serverID, userID string
	seriesID, parentID, recursive                                  string
}

type nextUpCachedEpisodes struct {
	items     []map[string]any
	expiresAt time.Time
}

type nextUpEpisodeCache struct {
	slots   chan struct{}
	mu      sync.Mutex
	entries map[nextUpEpisodeKey]nextUpCachedEpisodes
}

func nextUpListKey(up upstreamRequestSnapshot, seriesID string, query url.Values) nextUpEpisodeKey {
	return nextUpEpisodeKey{
		sourceID: up.sourceID, generationID: up.generationID, endpointKey: up.endpointKey,
		baseURL: up.baseURL, serverID: up.serverID, userID: up.userID,
		seriesID: seriesID, parentID: query.Get("ParentId"), recursive: query.Get("Recursive"),
	}
}

func (cache *nextUpEpisodeCache) lookup(key nextUpEpisodeKey, now time.Time) ([]map[string]any, bool) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if entry, ok := cache.entries[key]; ok && now.Before(entry.expiresAt) {
		return entry.items, true
	}
	delete(cache.entries, key)
	return nil, false
}

func (cache *nextUpEpisodeCache) remember(key nextUpEpisodeKey, items []map[string]any, now time.Time) {
	if len(items) > nextUpCacheListLimit {
		return
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.entries == nil {
		cache.entries = make(map[nextUpEpisodeKey]nextUpCachedEpisodes)
	}
	var oldestKey nextUpEpisodeKey
	var oldest time.Time
	for existingKey, entry := range cache.entries {
		if !now.Before(entry.expiresAt) {
			delete(cache.entries, existingKey)
		} else if oldest.IsZero() || entry.expiresAt.Before(oldest) {
			oldestKey, oldest = existingKey, entry.expiresAt
		}
	}
	if _, exists := cache.entries[key]; !exists && len(cache.entries) >= nextUpCacheEntries {
		delete(cache.entries, oldestKey)
	}
	cache.entries[key] = nextUpCachedEpisodes{items: items, expiresAt: now.Add(nextUpEpisodeCacheTTL)}
}

func nextUpEpisodeQuery(query url.Values) url.Values {
	projection := url.Values{
		"Fields":         {"Path,ProviderIds"},
		"EnableImages":   {"false"},
		"EnableUserData": {"false"},
	}
	for _, scope := range []string{"ParentId", "Recursive"} {
		if value := strings.TrimSpace(query.Get(scope)); value != "" {
			projection.Set(scope, value)
		}
	}
	return projection
}

func (s *Server) loadNextUpEpisodes(ctx context.Context, ex *proxyExchange, seriesID string, query url.Values) nextUpEpisodeList {
	cache := &s.nextUpEpisodes
	key := nextUpListKey(ex.upstream, seriesID, query)
	if items, ok := cache.lookup(key, time.Now()); ok {
		return nextUpEpisodeList{items: items, upstream: ex.upstream, complete: true}
	}
	select {
	case cache.slots <- struct{}{}:
		defer func() { <-cache.slots }()
	case <-ctx.Done():
		return nextUpEpisodeList{}
	}
	if ctx.Err() != nil {
		return nextUpEpisodeList{}
	}
	if items, ok := cache.lookup(key, time.Now()); ok {
		return nextUpEpisodeList{items: items, upstream: ex.upstream, complete: true}
	}
	items, complete, upstream := s.fetchCompleteEpisodes(ctx, ex, "/Shows/"+url.PathEscape(seriesID)+"/Episodes", query)
	totalKnown := complete
	for index, item := range items {
		totalKnown = totalKnown && nextUpEpisodeInSeries(item, seriesID)
		items[index] = nextUpEpisodeFields(item)
	}
	if totalKnown && ctx.Err() == nil {
		cache.remember(nextUpListKey(upstream, seriesID, query), items, time.Now())
	}
	return nextUpEpisodeList{items: items, upstream: upstream, complete: complete, learnChildCount: totalKnown}
}

func nextUpEpisodeFields(item map[string]any) map[string]any {
	fields := [...]string{
		"Id", "Name", "Type", "MediaType", "IsFolder", "ServerId", "SeriesId", "SeriesName", "SeasonId", "SeasonName",
		"RunTimeTicks", "IndexNumber", "ParentIndexNumber", "Path", "ProviderIds",
	}
	projected := make(map[string]any, len(fields))
	for _, name := range fields {
		if value, ok := field(item, name); ok {
			projected[name] = value
		}
	}
	return projected
}
