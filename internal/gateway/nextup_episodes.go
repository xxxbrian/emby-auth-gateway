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
	cached          bool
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
	init    sync.Once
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

func (cache *nextUpEpisodeCache) snapshot(now time.Time) map[nextUpEpisodeKey][]map[string]any {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	retained := make(map[nextUpEpisodeKey][]map[string]any, len(cache.entries))
	for key, entry := range cache.entries {
		if now.Before(entry.expiresAt) {
			retained[key] = entry.items
		}
	}
	return retained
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

func (cache *nextUpEpisodeCache) acquire(ctx context.Context) bool {
	cache.init.Do(func() { cache.slots = make(chan struct{}, nextUpFetchConcurrency) })
	select {
	case cache.slots <- struct{}{}:
		if ctx.Err() == nil {
			return true
		}
		<-cache.slots
	case <-ctx.Done():
	}
	return false
}

func (s *Server) loadNextUpEpisodes(ctx context.Context, ex *proxyExchange, seriesID string, query url.Values) nextUpEpisodeList {
	cache := &s.nextUpEpisodes
	if !cache.acquire(ctx) {
		return nextUpEpisodeList{}
	}
	defer func() { <-cache.slots }()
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

func (s *Server) fetchNextUpEpisodeProjection(ctx context.Context, ex *proxyExchange, seriesID string, query url.Values) (map[string]any, upstreamRequestSnapshot) {
	cache := &s.nextUpEpisodes
	if !cache.acquire(ctx) {
		return nil, ex.upstream
	}
	defer func() { <-cache.slots }()
	value, status, upstream, err := s.fetchBackendJSONFrom(ctx, ex, ex.upstream, "/Shows/"+url.PathEscape(seriesID)+"/Episodes", query.Encode())
	if items := extractItems(value); err == nil && status >= 200 && status < 300 && len(items) == 1 {
		return items[0], upstream
	}
	return nil, upstream
}

func nextUpEpisodeFields(item map[string]any) map[string]any {
	fields := [...]string{
		"Id", "Name", "Type", "MediaType", "IsFolder", "ServerId", "SeriesId", "SeriesName", "SeasonId", "SeasonName",
		"RunTimeTicks", "IndexNumber", "ParentIndexNumber", "ParentId", "Path", "ProviderIds",
	}
	projected := make(map[string]any, len(fields))
	for _, name := range fields {
		if value, ok := field(item, name); ok {
			projected[name] = value
		}
	}
	return projected
}
