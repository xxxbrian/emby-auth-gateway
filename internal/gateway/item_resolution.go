package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

var errPersonalUpstream = errors.New("personal upstream unavailable")

const itemResolutionEvidence = "Type,MediaType,SeriesId,SeasonId,RecursiveItemCount,ChildCount,SortName,Path,ProviderIds"

func writePersonalError(w http.ResponseWriter, storeMessage string, err error) {
	if errors.Is(err, ErrStoreUnavailable) {
		http.Error(w, storeMessage, http.StatusInternalServerError)
		return
	}
	http.Error(w, "backend unavailable", http.StatusBadGateway)
}

type resolutionOutcome int

const (
	resolutionMissing resolutionOutcome = iota
	resolutionFingerprintMismatch
	resolutionKeep
	resolutionUnconfirmed
)

type resolvedItem struct {
	item           map[string]any
	projection     map[string]any
	excludedFields map[string]bool
	state          *PlaybackState
	upstream       upstreamRequestSnapshot
	outcome        resolutionOutcome
	recency        time.Time
}

type itemResolutionRequest struct {
	ids              []string
	query            url.Values
	sortBy           []string
	match            func(map[string]any) bool
	projectionWindow *localPage
	stateFilter      PlaybackStateFilter
	orderTime        map[string]time.Time

	preloaded               map[string]*PlaybackState
	repairEpisodeMembership bool
}

type itemResolutionBatch struct {
	items         []map[string]any
	upstream      upstreamRequestSnapshot
	orphanMissing bool
}

func (s *Server) fetchIDResolutionBatch(ctx context.Context, ex *proxyExchange, upstream upstreamRequestSnapshot, query url.Values, ids []string) (itemResolutionBatch, error) {
	requested := setIDResolutionBatch(query, ids)
	if upstream.baseURL == "" {
		var err error
		upstream, err = s.personalUpstreamSnapshot(ctx, ex.session)
		if err != nil {
			return itemResolutionBatch{}, fmt.Errorf("%w: %w", errPersonalUpstream, err)
		}
	}
	value, status, upstream, err := s.fetchBackendJSONFrom(ctx, ex, upstream, userItemsPath(ex.session.SyntheticUserID), query.Encode())
	batch := itemResolutionBatch{upstream: upstream}
	if err != nil {
		return batch, fmt.Errorf("%w: %w", errPersonalUpstream, err)
	}
	if status < 200 || status >= 300 {
		return batch, fmt.Errorf("%w: backend status %d", errPersonalUpstream, status)
	}
	batch.items = extractItems(value)
	if batch.items == nil {
		return batch, fmt.Errorf("%w: invalid item list", errPersonalUpstream)
	}
	batch.orphanMissing = !hasLibraryScope(query) && idResolutionResponseComplete(value, requested, batch.items)
	return batch, nil
}

func (req itemResolutionRequest) projections() (projection, verification url.Values, excluded map[string]bool) {
	projection = queryForIDResolution(req.query, true)
	verification = queryForBackendMembership(projection)
	verification.Set("Fields", itemResolutionEvidence)
	appendResolutionFields(verification, req.sortBy)
	if hasExplicitItemFields(projection) {
		fields := splitFilterValues(takeQueryValuesFold(projection, "Fields"))
		requested := lowerSet(fields)
		excluded = map[string]bool{}
		for field := range strings.SplitSeq(verification.Get("Fields"), ",") {
			key := strings.ToLower(field)
			if !requested[key] {
				fields = append(fields, field)
				excluded[key] = true
			}
		}
		delete(excluded, "type")
		projection.Set("Fields", strings.Join(fields, ","))
	}
	return projection, verification, excluded
}

func (s *Server) resolveItemsByID(ctx context.Context, ex *proxyExchange, req itemResolutionRequest) ([]resolvedItem, error) {
	projection, verification, excluded := req.projections()
	window := req.projectionWindow
	entries := make([]resolvedItem, 0, len(req.ids))
	now := time.Now().UTC()
	start := 0
	for batchIDs := range slices.Chunk(req.ids, personalIDBatchLimit) {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("%w: %w", errPersonalUpstream, err)
		}
		full := window == nil || (window.limit > 0 && start < window.start+window.limit && start+len(batchIDs) > window.start)
		start += len(batchIDs)
		q := verification
		if full {
			q = projection
		}
		batch, err := s.fetchIDResolutionBatch(ctx, ex, upstreamRequestSnapshot{}, q, batchIDs)
		if err != nil {
			return nil, err
		}
		byID := resolvedItemsByID(batch.items)
		var evidenceByID map[string]map[string]any
		if full {
			expected := make(map[string]string)
			for _, id := range batchIDs {
				if state := req.preloaded[id]; state != nil && state.Fingerprint != "" {
					expected[id] = state.Fingerprint
				}
			}
			evidenceByID, err = batch.completeProjectionEvidence(ctx, ex, verification, byID, expected)
			if err != nil {
				return nil, err
			}
		}
		orphanMissing := (window == nil || req.repairEpisodeMembership) && batch.orphanMissing
		for _, id := range batchIDs {
			state := req.preloaded[id]
			item, ok := byID[id]
			if !ok && (!orphanMissing || state == nil) {
				continue
			}
			evidence := item
			if verified := evidenceByID[id]; verified != nil {
				evidence = verified
			}
			if ok && !req.match(evidence) {
				continue
			}
			entry := resolvedItem{item: evidence, state: state, upstream: batch.upstream, outcome: resolutionKeep, recency: req.orderTime[id]}
			if full {
				entry.projection, entry.excludedFields = item, excluded
			}
			if window != nil && state != nil {
				preview := *state
				entry.outcome = reconcileResolvedItem(&preview, evidence, ok, now)
				entry.state = &preview
			}
			entries = append(entries, entry)
		}
	}
	if window == nil {
		if err := s.reconcileReadStates(ctx, ex.session, entries, now, PlaybackState.ItemResolutionChangedFrom); err != nil {
			return nil, err
		}
		entries = slices.DeleteFunc(entries, func(entry resolvedItem) bool { return entry.outcome != resolutionKeep })
	}
	for index := range entries {
		if entries[index].state == nil {
			id, _ := stringField(entries[index].item, "Id")
			entries[index].state = &PlaybackState{ItemID: id}
		}
	}
	return entries, nil
}

// completeProjectionEvidence checks identity fields omitted from an upstream default DTO.
func (b itemResolutionBatch) completeProjectionEvidence(ctx context.Context, ex *proxyExchange, query url.Values, projected map[string]map[string]any, expected map[string]string) (map[string]map[string]any, error) {
	var missing []string
	for _, id := range slices.Sorted(maps.Keys(expected)) {
		if item := projected[id]; item != nil && missingIdentityEvidence(expected[id], itemFingerprint(item)) {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil, nil
	}
	batch, err := ex.server.fetchIDResolutionBatch(ctx, ex, b.upstream, query, missing)
	if err != nil {
		return nil, err
	}
	evidence, completed := resolvedItemsByID(batch.items), make(map[string]map[string]any, len(missing))
	for _, id := range missing {
		if evidence[id] == nil || !fingerprintsCompatible(itemFingerprint(projected[id]), itemFingerprint(evidence[id])) {
			return nil, errPersonalUpstream
		}
		completed[id] = evidence[id]
	}
	return completed, nil
}

func missingIdentityEvidence(expected, actual string) bool {
	supplied := fingerprintParts(actual)
	for key := range fingerprintParts(expected) {
		if (key == "path" || strings.HasPrefix(key, "provider.")) && !supplied.Has(key) {
			return true
		}
	}
	return false
}

func reconcileResolvedItem(state *PlaybackState, item map[string]any, present bool, now time.Time) resolutionOutcome {
	if state == nil {
		return resolutionMissing
	}
	if !present {
		if state.OrphanedAt == nil {
			state.OrphanedAt = &now
		}
		return resolutionMissing
	}
	compatible, confirmed := reconcileFingerprint(state, itemFingerprint(item))
	if !compatible {
		if state.OrphanedAt == nil {
			state.OrphanedAt = &now
		}
		return resolutionFingerprintMismatch
	}
	if state.OrphanedAt != nil && !confirmed {
		return resolutionUnconfirmed
	}
	state.OrphanedAt = nil
	if state.LastSeenAt == nil || state.LastSeenAt.Before(now) {
		state.LastSeenAt = &now
	}
	mergeItemMetadata(state, item)
	return resolutionKeep
}

func (s *Server) reconcileReadStates(ctx context.Context, session *Session, entries []resolvedItem, now time.Time, changed func(PlaybackState, PlaybackState) bool) error {
	var ids []string
	pending := map[string]resolvedItem{}
	for index := range entries {
		entry := &entries[index]
		if entry.state == nil {
			entry.outcome = resolutionKeep
			continue
		}
		preview := *entry.state
		entry.outcome = reconcileResolvedItem(&preview, entry.item, entry.item != nil, now)
		if changed(preview, *entry.state) {
			entry.outcome = resolutionUnconfirmed
			if _, exists := pending[preview.ItemID]; !exists {
				ids = append(ids, preview.ItemID)
			}
			pending[preview.ItemID] = resolvedItem{item: entry.item, outcome: resolutionMissing}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	if err := s.store.UpdatePlaybackResolutions(ctx, session.GatewayUserID, ids, func(current *PlaybackState) {
		outcome := applyReadResolution(current, pending[current.ItemID].item, now, session.SyntheticUserID, changed)
		pending[current.ItemID] = resolvedItem{state: current, outcome: outcome}
	}); err != nil {
		return fmt.Errorf("%w: save playback resolution: %w", ErrStoreUnavailable, err)
	}
	for index := range entries {
		entry := &entries[index]
		if entry.state == nil {
			continue
		}
		if result, ok := pending[entry.state.ItemID]; ok {
			if result.state == nil {
				result.state = &PlaybackState{ItemID: entry.state.ItemID}
			}
			*entry.state, entry.outcome = *result.state, result.outcome
		}
	}
	return nil
}

func applyReadResolution(current *PlaybackState, item map[string]any, now time.Time, syntheticUserID string, changed func(PlaybackState, PlaybackState) bool) resolutionOutcome {
	next := *current
	outcome := reconcileResolvedItem(&next, item, item != nil, now)
	if changed(next, *current) {
		next.SyntheticUserID = cmp.Or(next.SyntheticUserID, syntheticUserID)
		next.BoundDisplayNames(*current)
		*current = next
	}
	return outcome
}

func uniqueRequestedItemIDs(items []map[string]any, requested map[string]bool) map[string]bool {
	seen := map[string]bool{}
	for _, item := range items {
		id, _ := stringField(item, "Id")
		if id == "" || (requested != nil && !requested[id]) {
			continue
		}
		seen[id] = true
	}
	return seen
}

func idResolutionResponseComplete(value any, requested map[string]bool, items []map[string]any) bool {
	if requested == nil {
		return false
	}
	total, ok := totalRecordCount(value)
	if !ok {
		return false
	}
	obj, _ := value.(map[string]any)
	rows, ok := obj["Items"].([]any)
	if !ok || len(rows) != total {
		return false
	}
	found := uniqueRequestedItemIDs(items, requested)
	if len(found) != total || total > len(requested) {
		return false
	}
	return true
}

func (s *Server) fetchEpisodePage(ctx context.Context, ex *proxyExchange, path string, baseQuery url.Values, upstream upstreamRequestSnapshot, start int) (any, int, upstreamRequestSnapshot, error) {
	q := cloneQuery(baseQuery)
	q.Set("StartIndex", strconv.Itoa(start))
	q.Set("Limit", strconv.Itoa(personalScanBatchLimit))
	q.Set("EnableTotalRecordCount", "true")
	return s.fetchBackendJSONFrom(ctx, ex, upstream, path, q.Encode())
}

func (s *Server) fetchCompleteEpisodes(ctx context.Context, ex *proxyExchange, path string, baseQuery url.Values) ([]map[string]any, bool, upstreamRequestSnapshot) {
	upstream := ex.upstream
	if upstream.baseURL == "" {
		var err error
		upstream, err = s.personalUpstreamSnapshot(ctx, ex.session)
		if err != nil {
			return nil, false, upstream
		}
	}
	var (
		all   []map[string]any
		seen  = map[string]bool{}
		total = -1
		start = 0
	)
	for start < personalScanItemLimit && ctx.Err() == nil {
		value, status, snap, err := s.fetchEpisodePage(ctx, ex, path, baseQuery, upstream, start)
		if start > 0 && snap != upstream {
			return nil, false, snap
		}
		if err != nil || status < 200 || status >= 300 {
			return all, false, snap
		}
		upstream = snap
		if n, ok := totalRecordCount(value); ok {
			if n < 0 || n > personalScanItemLimit || (total >= 0 && n != total) {
				break
			}
			total = n
		}
		if obj, ok := value.(map[string]any); ok {
			value = obj["Items"]
		}
		batch, ok := value.([]any)
		if !ok || len(batch) > personalScanItemLimit-start || (total >= 0 && start+len(batch) > total) {
			break
		}
		for _, row := range batch {
			item, _ := row.(map[string]any)
			id, _ := stringField(item, "Id")
			if id == "" || seen[id] {
				return all, false, upstream
			}
			seen[id] = true
			all = append(all, item)
		}
		if total >= 0 && len(all) == total {
			return all, true, upstream
		}
		if len(batch) == 0 || (total < 0 && len(batch) < personalScanBatchLimit) {
			break
		}
		start += len(batch)
	}
	return all, false, upstream
}

func (after PlaybackState) ItemResolutionChangedFrom(before PlaybackState) bool {
	if before.OrphanedAt != after.OrphanedAt || before.SyntheticUserID != after.SyntheticUserID {
		return true
	}
	after.BoundDisplayNames(before)
	return before.ItemName != after.ItemName ||
		before.ItemType != after.ItemType ||
		before.SeriesID != after.SeriesID ||
		before.SeriesName != after.SeriesName ||
		before.SeasonID != after.SeasonID ||
		before.IndexNumber != after.IndexNumber ||
		before.ParentIndexNumber != after.ParentIndexNumber ||
		before.RunTimeTicks != after.RunTimeTicks ||
		before.Fingerprint != after.Fingerprint
}

// BoundDisplayNames limits changed names to the stored display length without rewriting existing values.
func (state *PlaybackState) BoundDisplayNames(before PlaybackState) {
	bound := func(name, previous string) string {
		if len(name) > 255 && name != previous {
			runes := []rune(name)
			return string(runes[:min(255, len(runes))])
		}
		return name
	}
	state.ItemName = bound(state.ItemName, before.ItemName)
	state.SeriesName = bound(state.SeriesName, before.SeriesName)
}

func resolvedItemsByID(items []map[string]any) map[string]map[string]any {
	byID := make(map[string]map[string]any, len(items))
	for _, item := range items {
		if id, ok := stringField(item, "Id"); ok {
			byID[id] = item
		}
	}
	return byID
}

func queryForIDResolution(q url.Values, membership bool) url.Values {
	cloned := cloneQuery(q)
	for name := range cloned {
		if !isIDResolutionProjectionParam(name) && !(membership && isLibraryScopeParam(name)) {
			cloned.Del(name)
		}
	}
	return cloned
}

func hasExplicitItemFields(q url.Values) bool {
	fields := splitFilterValues(queryValuesFold(q, "Fields"))
	return len(fields) > 0 && !slices.Contains(fields, "*")
}

func isIDResolutionProjectionParam(name string) bool {
	switch strings.ToLower(name) {
	case "fields", "enableimagetypes", "imagetypelimit", "enableimages", "enableuserdata", "enableuserdatas":
		return true
	default:
		return false
	}
}

func setIDResolutionBatch(q url.Values, ids []string) map[string]bool {
	q.Set("Ids", strings.Join(ids, ","))
	q.Set("Limit", strconv.Itoa(len(ids)))
	q.Set("EnableTotalRecordCount", "true")
	requested := make(map[string]bool, len(ids))
	for _, id := range ids {
		requested[id] = true
	}
	return requested
}

func isLibraryScopeParam(name string) bool {
	return strings.EqualFold(name, "ParentId") || strings.EqualFold(name, "Recursive")
}

func hasLibraryScope(q url.Values) bool {
	for name, values := range q {
		if isLibraryScopeParam(name) && len(values) > 0 && strings.TrimSpace(values[0]) != "" {
			return true
		}
	}
	return false
}

// hasRestrictiveScope reports whether q narrows library ancestry below the
// user's full library. Recursive=true without ParentId spans the full library
// and remains estimable for negative totals.
func hasRestrictiveScope(q url.Values) bool {
	if strings.TrimSpace(firstQueryValueFold(q, "ParentId")) != "" {
		return true
	}
	if raw := strings.TrimSpace(firstQueryValueFold(q, "Recursive")); raw != "" && !strings.EqualFold(raw, "true") {
		return true
	}
	return false
}

func itemMatchesResolutionQuery(item map[string]any, q url.Values) bool {
	if mediaTypes := lowerSet(splitFilterValues(q["MediaTypes"])); len(mediaTypes) > 0 {
		mediaType, _ := stringField(item, "MediaType")
		if !mediaTypes[strings.ToLower(mediaType)] {
			return false
		}
	}
	if includeTypes := lowerSet(splitFilterValues(q["IncludeItemTypes"])); len(includeTypes) > 0 {
		itemType, _ := stringField(item, "Type")
		if !includeTypes[strings.ToLower(itemType)] {
			return false
		}
	}
	if excludeTypes := lowerSet(splitFilterValues(q["ExcludeItemTypes"])); len(excludeTypes) > 0 {
		itemType, _ := stringField(item, "Type")
		if excludeTypes[strings.ToLower(itemType)] {
			return false
		}
	}
	if seriesID := strings.TrimSpace(q.Get("SeriesId")); seriesID != "" {
		itemSeriesID, _ := stringField(item, "SeriesId")
		if itemSeriesID != seriesID {
			return false
		}
	}
	return true
}

func lowerSet(values []string) map[string]bool {
	set := map[string]bool{}
	for _, value := range values {
		if value != "" {
			set[strings.ToLower(value)] = true
		}
	}
	return set
}
