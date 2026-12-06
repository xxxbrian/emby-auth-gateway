package gateway

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	personalPageAttempts          = 3
	personalNegativeMaxBatchLimit = 500
	personalNegativeMaxFetches    = 50
	negativeCursorTTL             = 30 * time.Second
	negativeCursorMaxEntries      = 64
	negativeCursorMaxPoints       = 32
)

// localPage holds normalized StartIndex and Limit values for local paging.
type localPage struct{ start, limit int }

func localPageFromQuery(q url.Values) localPage {
	return localPage{start: max(intQueryFold(q, "StartIndex", 0), 0), limit: max(intQueryFold(q, "Limit", 0), 0)}
}

// pageSlice slices items according to page and returns a non-nil window and
// the full count before paging.
func pageSlice[T any](items []T, page localPage) ([]T, int) {
	total, start := len(items), max(page.start, 0)
	if start >= total {
		return []T{}, total
	}
	if page.limit <= 0 || page.limit >= total-start {
		return items[start:], total
	}
	return items[start : start+page.limit], total
}

func (s *Server) resolveCandidatePage(ex *proxyExchange, page localPage, req itemResolutionRequest, selectItems func([]resolvedItem) ([]resolvedItem, error)) ([]resolvedItem, int, error) {
	ctx := ex.r.Context()
	if page != (localPage{}) || (len(req.sortBy) > 0 && !hasExplicitItemFields(req.query)) {
		req.projectionWindow = &localPage{}
		if len(req.sortBy) == 0 && !hasRestrictiveScope(req.query) && !req.repairEpisodeMembership {
			window, _ := pageSlice(req.ids, page)
			req.projectionWindow = &localPage{start: page.start, limit: len(window)}
		}
	}
	verified, err := s.resolveItemsByID(ctx, ex, req)
	if err != nil {
		return nil, 0, err
	}
	byID := make(map[string]*resolvedItem, len(verified))
	for index := range verified {
		byID[verified[index].state.ItemID] = &verified[index]
	}
	now := time.Now().UTC()
	for range personalPageAttempts {
		kept, err := selectItems(verified)
		if err != nil {
			return nil, 0, err
		}
		paged, total := pageSlice(kept, page)
		if req.projectionWindow == nil || len(paged) == 0 {
			return paged, total, nil
		}
		if err := s.hydrateCandidates(ex, req, paged, byID); err != nil {
			return nil, 0, err
		}
		stale, err := s.refreshCandidatePage(ex, paged, byID, req, now)
		if err != nil {
			return nil, 0, err
		}
		if !stale {
			return paged, total, nil
		}
	}
	return nil, 0, errPersonalUpstream
}

func (s *Server) hydrateCandidates(ex *proxyExchange, req itemResolutionRequest, page []resolvedItem, verified map[string]*resolvedItem) error {
	var ids []string
	for _, entry := range page {
		if entry.projection == nil {
			ids = append(ids, entry.state.ItemID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	projection, verification := req.projections()
	ctx := ex.r.Context()
	for batchIDs := range slices.Chunk(ids, personalIDBatchLimit) {
		batch, err := s.fetchIDResolutionBatch(ctx, ex, upstreamRequestSnapshot{}, projection, batchIDs)
		if err != nil {
			return err
		}
		projected := resolvedItemsByID(batch.items)
		expected := make(map[string]string, len(batchIDs))
		for _, id := range batchIDs {
			expected[id] = itemFingerprint(verified[id].item)
		}
		evidence, err := batch.completeProjectionEvidence(ctx, ex, verification, projected, expected)
		if err != nil {
			return err
		}
		for _, id := range batchIDs {
			item := projected[id]
			actual := itemFingerprint(item)
			if evidence[id] != nil {
				actual = itemFingerprint(evidence[id])
			}
			if item == nil || missingIdentityEvidence(expected[id], actual) || !fingerprintsCompatible(expected[id], actual) {
				return errPersonalUpstream
			}
			verified[id].projection, verified[id].upstream = item, batch.upstream
		}
	}
	return nil
}

func (s *Server) refreshCandidatePage(ex *proxyExchange, page []resolvedItem, verified map[string]*resolvedItem, req itemResolutionRequest, now time.Time) (bool, error) {
	ctx := ex.r.Context()
	states, err := s.store.ListPlaybackStates(ctx, ex.session.GatewayUserID, req.stateFilter)
	if err != nil {
		return false, fmt.Errorf("%w: reload candidate playback states: %w", ErrStoreUnavailable, err)
	}
	current, stale := playbackStatesByID(states), false
	for id, entry := range verified {
		fresh := current[id]
		if reflect.DeepEqual(req.preloaded[id], fresh) {
			continue
		}
		req.preloaded[id] = fresh
		entry.outcome = resolutionMissing
		if fresh != nil {
			preview := *fresh
			entry.outcome = reconcileResolvedItem(&preview, entry.item, entry.item != nil, now)
			if recency := stateRecency(preview); !recency.Equal(stateRecency(*entry.state)) {
				entry.recency = recency
			}
			entry.state = &preview
		}
		stale = true
	}
	if stale {
		return true, nil
	}
	writes := make([]resolvedItem, 0, len(page))
	for _, entry := range page {
		if state := req.preloaded[entry.state.ItemID]; state != nil {
			entry.state = state
			writes = append(writes, entry)
		}
	}
	if req.repairEpisodeMembership {
		writes = appendPageEpisodeRepairs(writes, page, verified, req.preloaded)
	}
	if err := s.reconcileReadStates(ctx, ex.session, writes, now, PlaybackState.ItemResolutionChangedFrom); err != nil {
		return false, err
	}
	for _, result := range writes {
		entry := verified[result.state.ItemID]
		before, after := *entry.state, *result.state
		before.LastSeenAt, after.LastSeenAt = nil, nil
		stale = stale || !reflect.DeepEqual(before, after) || entry.outcome != result.outcome
		if recency := stateRecency(after); !recency.Equal(stateRecency(before)) {
			entry.recency = recency
		}
		entry.state, entry.outcome = result.state, result.outcome
	}
	for index := range page {
		page[index] = *verified[page[index].state.ItemID]
	}
	return stale, nil
}

func stripCandidateEvidenceFields(page []resolvedItem, query url.Values) {
	if !hasExplicitItemFields(query) {
		return
	}
	requested := lowerSet(splitFilterValues(queryValuesFold(query, "Fields")))
	evidence := lowerSet(strings.Split(itemResolutionEvidence, ","))
	for _, entry := range page {
		maps.DeleteFunc(entry.projection, func(field string, _ any) bool {
			field = strings.ToLower(field)
			return field != "type" && evidence[field] && !requested[field]
		})
	}
}

func appendPageEpisodeRepairs(writes, page []resolvedItem, verified map[string]*resolvedItem, originals map[string]*PlaybackState) []resolvedItem {
	seriesIDs, seasonIDs := aggregateItemIDs(resolvedItemMaps(page))
	if len(seriesIDs)+len(seasonIDs) == 0 {
		return writes
	}
	paged := uniqueRequestedItemIDs(resolvedItemMaps(page), nil)
	for _, entry := range verified {
		after := entry.state
		before := originals[after.ItemID]
		if before != nil && !paged[after.ItemID] && episodeContainerMembership(*before, seriesIDs, seasonIDs) != episodeContainerMembership(*after, seriesIDs, seasonIDs) {
			writes = append(writes, resolvedItem{item: entry.item, state: before})
		}
	}
	return writes
}

func playbackStatesByID(states []PlaybackState) map[string]*PlaybackState {
	byID := make(map[string]*PlaybackState, len(states))
	for index := range states {
		byID[states[index].ItemID] = &states[index]
	}
	return byID
}

func queryValuesFold(q url.Values, name string) []string {
	values := append([]string(nil), q[name]...)
	var variants []string
	for key := range q {
		if key != name && strings.EqualFold(key, name) {
			variants = append(variants, key)
		}
	}
	slices.Sort(variants)
	for _, key := range variants {
		values = append(values, q[key]...)
	}
	return values
}

func firstQueryValueFold(q url.Values, name string) string {
	if values := queryValuesFold(q, name); len(values) > 0 {
		return values[0]
	}
	return ""
}

func intQueryFold(q url.Values, name string, fallback int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(firstQueryValueFold(q, name))); err == nil {
		return v
	}
	return fallback
}

type negativeScanCheckpoint struct {
	kept, backendStart, prefixExcluded int
	knownExcluded                      int
	estimateFromStates                 bool
}

type negativeScanCursorEntry struct {
	expiresAt     time.Time
	upstreamKey   string
	upstreamTotal int
	points        []negativeScanCheckpoint // sorted ascending by kept
}

// negativeScanCursors caches short-lived kept->backend offset checkpoints so
// sequential negative pagination skips previously scanned exclusions.
type negativeScanCursors struct {
	mu      sync.Mutex
	entries map[string]*negativeScanCursorEntry
}

func (c *negativeScanCursors) lookup(key string, targetKept int, now time.Time) (negativeScanCheckpoint, string, int, bool) {
	if targetKept <= 0 {
		return negativeScanCheckpoint{}, "", 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[key]
	if entry == nil || now.After(entry.expiresAt) {
		delete(c.entries, key)
		return negativeScanCheckpoint{}, "", 0, false
	}
	best := -1
	for i, pt := range entry.points {
		if pt.kept > targetKept {
			break
		}
		best = i
	}
	if best < 0 || entry.points[best].backendStart <= 0 {
		return negativeScanCheckpoint{}, "", 0, false
	}
	return entry.points[best], entry.upstreamKey, entry.upstreamTotal, true
}

func (c *negativeScanCursors) delete(key string) {
	c.mu.Lock()
	delete(c.entries, key)
	c.mu.Unlock()
}

func (c *negativeScanCursors) record(key, upstreamKey string, upstreamTotal int, points []negativeScanCheckpoint, now time.Time) {
	if upstreamTotal < 0 || len(points) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]*negativeScanCursorEntry)
	}
	var oldestKey string
	var oldestAt time.Time
	for k, existing := range c.entries {
		if now.After(existing.expiresAt) {
			delete(c.entries, k)
		} else if oldestKey == "" || existing.expiresAt.Before(oldestAt) {
			oldestKey, oldestAt = k, existing.expiresAt
		}
	}
	entry := c.entries[key]
	if entry == nil || entry.upstreamKey != upstreamKey || entry.upstreamTotal != upstreamTotal {
		if entry == nil && len(c.entries) >= negativeCursorMaxEntries && oldestKey != "" {
			delete(c.entries, oldestKey)
		}
		entry = &negativeScanCursorEntry{upstreamKey: upstreamKey, upstreamTotal: upstreamTotal}
		c.entries[key] = entry
	}
	entry.expiresAt = now.Add(negativeCursorTTL)
	entry.points = mergeNegativeCheckpoints(entry.points, points)
}

func mergeNegativeCheckpoints(existing, added []negativeScanCheckpoint) []negativeScanCheckpoint {
	byKept := make(map[int]negativeScanCheckpoint, len(existing)+len(added))
	for _, pt := range existing {
		byKept[pt.kept] = pt
	}
	for _, pt := range added {
		byKept[pt.kept] = pt
	}
	merged := make([]negativeScanCheckpoint, 0, len(byKept))
	for _, pt := range byKept {
		merged = append(merged, pt)
	}
	slices.SortFunc(merged, func(a, b negativeScanCheckpoint) int { return a.kept - b.kept })
	if len(merged) <= negativeCursorMaxPoints {
		return merged
	}
	trimmed := make([]negativeScanCheckpoint, 0, negativeCursorMaxPoints)
	last := len(merged) - 1
	for i := range negativeCursorMaxPoints - 1 {
		trimmed = append(trimmed, merged[(i*last)/(negativeCursorMaxPoints-1)])
	}
	return append(trimmed, merged[last])
}

func negativeScanCursorKey(userID, escapedRel string, pq personalQuery, states []PlaybackState) string {
	q := cloneQuery(pq.backend)
	takeQueryValuesFold(q, "StartIndex")
	takeQueryValuesFold(q, "Limit")
	var b strings.Builder
	b.WriteString(userID + "\x00" + escapedRel + "\x00" + q.Encode() + "\x00")
	for _, f := range pq.filters {
		b.WriteString(f.name + "=" + strconv.FormatBool(f.want) + ";")
	}
	return b.String() + "\x00" + negativeStatesDigest(states)
}

// negativeStatesDigest hashes membership-relevant fields order-independently
// so any local state mutation invalidates cached scan offsets automatically.
func negativeStatesDigest(states []PlaybackState) string {
	var acc [32]byte
	for _, st := range states {
		var flags byte
		for i, cond := range [...]bool{st.Played, st.IsFavorite, st.PlaybackPositionTicks > 0, st.HideFromResume, st.OrphanedAt != nil, st.Likes != nil, st.Likes != nil && *st.Likes} {
			if cond {
				flags |= 1 << i
			}
		}
		identity := st.Fingerprint
		if !strings.HasPrefix(identity, fingerprintVersion) {
			identity += "\x00" + st.ItemName
		}
		sum := sha256.Sum256([]byte(st.ItemID + "\x00" + string([]byte{flags}) + "\x00" + strings.ToLower(st.ItemType) + "\x00" + st.SeriesID + "\x00" + st.SeasonID + "\x00" + identity))
		for i := range acc {
			acc[i] ^= sum[i]
		}
	}
	return base64.RawURLEncoding.EncodeToString(acc[:16])
}
