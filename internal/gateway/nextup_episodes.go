package gateway

import (
	"context"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	nextUpFetchConcurrency = 4
	nextUpEpisodeCacheTTL  = 30 * time.Second
	nextUpCacheEntries     = 256
	nextUpCacheListLimit   = 1024
	// Keep the original 64 x 256 episode budget, shared across series.
	nextUpCacheEpisodes = 16_384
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
	episodes := len(items)
	for existingKey, entry := range cache.entries {
		if existingKey == key || !now.Before(entry.expiresAt) {
			delete(cache.entries, existingKey)
		} else {
			episodes += len(entry.items)
		}
	}
	if len(cache.entries) >= nextUpCacheEntries || episodes > nextUpCacheEpisodes {
		oldestFirst := slices.SortedFunc(maps.Keys(cache.entries), func(a, b nextUpEpisodeKey) int {
			return cache.entries[a].expiresAt.Compare(cache.entries[b].expiresAt)
		})
		for _, oldest := range oldestFirst {
			episodes -= len(cache.entries[oldest].items)
			delete(cache.entries, oldest)
			if episodes <= nextUpCacheEpisodes && len(cache.entries) < nextUpCacheEntries {
				break
			}
		}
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
		return nextUpEpisodeList{upstream: ex.upstream}
	}
	defer func() { <-cache.slots }()
	if ex.route.kind == routeResumeItems {
		// One stalled show must not consume the whole Resume budget.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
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
