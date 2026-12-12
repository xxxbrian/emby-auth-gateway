package gateway

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

// Personal data handlers (resume/favorites/latest/next-up/sessions) run before
// rule-based endpoint selection and always fetch metadata from the DEFAULT
// endpoint: under the multi-endpoint model endpoints are CDN/ingress aliases of
// one Emby server, so fetching from one default endpoint avoids mixing views.

func (s *Server) handlePlaybackReport(ex *proxyExchange) {
	if err := s.recordPlaybackRequest(ex); err != nil {
		if errors.Is(err, domain.ErrBadRequest) {
			http.Error(ex.w, "bad request body", http.StatusBadRequest)
			return
		}
		s.noteUserDataWriteFailure(ex)
		http.Error(ex.w, "playback state unavailable", http.StatusInternalServerError)
		return
	}
	ex.w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handlePersonalStateWrite(ex *proxyExchange) bool {
	w, r, session := ex.w, ex.r, ex.session
	now := time.Now().UTC()
	updatesPlayed := false
	writeState := func(itemID string, update func(*domain.PlaybackState)) {
		state, err := s.stateForItem(r.Context(), session, itemID)
		if err != nil {
			s.noteUserDataWriteFailure(ex)
			http.Error(w, "user data unavailable", http.StatusInternalServerError)
			return
		}
		metadata := s.fetchPlaybackStateMetadata(ex, itemID)
		apply := func(state *domain.PlaybackState) bool {
			wasContainer := isPlaybackContainer(state.ItemType)
			itemType, confirmed := applyPlaybackStateEnrichment(state, metadata)
			if updatesPlayed && (wasContainer || isPlaybackContainer(itemType)) && (!confirmed || !isPlaybackContainer(itemType)) {
				return false
			}
			if state.LastPlayedDate == nil {
				if legacyRecency := stateRecency(*state); !legacyRecency.IsZero() {
					state.LastPlayedDate = &legacyRecency
				}
			}
			update(state)
			state.SyntheticUserID = session.SyntheticUserID
			state.UpdatedAt = time.Now().UTC()
			return true
		}
		valid := !updatesPlayed || apply(state)
		if valid && updatesPlayed && isPlaybackContainer(state.ItemType) {
			if err := s.setContainerPlayed(r.Context(), ex, *state); err != nil {
				s.noteUserDataWriteFailure(ex)
				http.Error(w, "episode state unavailable", http.StatusBadGateway)
				return
			}
		}
		if valid {
			state, err = s.personal.UpdatePlaybackState(r.Context(), session.GatewayUserID, itemID, func(current *domain.PlaybackState) {
				next := *current
				if valid = apply(&next); valid {
					*current = next
				}
			})
		}
		if err != nil {
			s.noteUserDataWriteFailure(ex)
			http.Error(w, "user data unavailable", http.StatusInternalServerError)
			return
		}
		if !valid {
			http.Error(w, "container identity unavailable", http.StatusBadGateway)
			return
		}
		writeJSON(w, http.StatusOK, userDataDTO(state))
	}

	itemID := ex.route.itemID
	remove := r.Method == http.MethodDelete || ex.route.deleteAlias
	switch ex.route.kind {
	case routePlayedItem:
		updatesPlayed = true
		writeState(itemID, func(state *domain.PlaybackState) {
			state.Played = !remove
			if state.Played {
				state.PlayCount++
				state.PlaybackPositionTicks = 0
				state.PlayedPercentage = floatPtr(100)
				state.LastPlayedDate = &now
			} else {
				state.PlaybackPositionTicks = 0
				state.PlayedPercentage = nil
			}
		})
	case routeFavoriteItem:
		writeState(itemID, func(state *domain.PlaybackState) {
			state.IsFavorite = !remove
		})
	case routeItemRating:
		likes, hasLikes := requestLikes(r)
		writeState(itemID, func(state *domain.PlaybackState) {
			if remove || !hasLikes {
				state.Likes = nil
			} else {
				state.Likes = &likes
			}
		})
	case routeItemUserData:
		body, err := readJSONBody(r, 2<<20)
		if err != nil {
			http.Error(w, "bad request body", http.StatusBadRequest)
			return true
		}
		_, updatesPlayed = boolField(body, "Played")
		writeState(itemID, func(state *domain.PlaybackState) {
			applyUserDataBodyToState(body, state, now)
		})
	case routeHideFromResume:
		hide, ok := requestHide(r)
		if !ok {
			http.Error(w, "bad request", http.StatusBadRequest)
			return true
		}
		writeState(itemID, func(state *domain.PlaybackState) {
			state.HideFromResume = hide
		})
	}
	return true
}

func (s *Server) setContainerPlayed(ctx context.Context, ex *proxyExchange, container domain.PlaybackState) error {
	session := ex.session
	query := url.Values{"ParentId": {container.ItemID}, "Recursive": {"true"}, "IncludeItemTypes": {"Episode"}}
	episodes, complete, _ := s.fetchCompleteEpisodes(ctx, ex, userItemsPath(session.SyntheticUserID), query)
	if !complete {
		return errors.New("incomplete container episode list")
	}
	seriesID, seasonID := container.SeriesID, ""
	if strings.EqualFold(container.ItemType, "Series") {
		seriesID = container.ItemID
	} else {
		seasonID = container.ItemID
	}
	byID := resolvedItemsByID(episodes)
	ids := itemIDsFromBaseItems(episodes)
	resolve := func(state *domain.PlaybackState) error {
		if state.ItemID == container.ItemID ||
			reconcileResolvedItem(state, byID[state.ItemID], true, container.UpdatedAt) != resolutionKeep ||
			(state.ItemType != "" && !strings.EqualFold(state.ItemType, "Episode")) {
			return fmt.Errorf("unexpected episode %q in container", state.ItemID)
		}
		if (seriesID != "" && state.SeriesID != "" && state.SeriesID != seriesID) ||
			(seasonID != "" && state.SeasonID != "" && state.SeasonID != seasonID) {
			return fmt.Errorf("episode %q is outside the container", state.ItemID)
		}
		state.SeriesID = cmp.Or(state.SeriesID, seriesID)
		state.SeasonID = cmp.Or(state.SeasonID, seasonID)
		state.ItemType = "Episode"
		state.SyntheticUserID = session.SyntheticUserID
		return nil
	}
	states, err := s.personal.ListPlaybackStatesByItemIDs(ctx, session.GatewayUserID, ids)
	if err != nil {
		return err
	}
	for _, id := range ids {
		candidate := domain.PlaybackState{ItemID: id}
		if state := states[id]; state != nil {
			candidate = *state
		}
		if err := resolve(&candidate); err != nil {
			return err
		}
	}
	return s.personal.SetEpisodesPlayed(ctx, session.GatewayUserID, ids, container.Played, resolve)
}

func (s *Server) handleDisplayPreferences(ex *proxyExchange) bool {
	w, r, session := ex.w, ex.r, ex.session
	parts := ex.route.segments
	client := r.URL.Query().Get("Client")
	if client == "" {
		client = session.Client
	}
	if r.Method == http.MethodGet {
		preference, err := s.personal.FindDisplayPreference(r.Context(), session.GatewayUserID, parts[1], client)
		if err != nil || preference == nil || strings.TrimSpace(preference.PayloadJSON) == "" {
			writeJSON(w, http.StatusOK, map[string]any{})
			return true
		}
		writeRawJSON(w, http.StatusOK, []byte(preference.PayloadJSON))
		return true
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			http.Error(w, "display preferences too large", http.StatusRequestEntityTooLarge)
			return true
		}
		http.Error(w, "bad request body", http.StatusBadRequest)
		return true
	}
	if len(bytes.TrimSpace(data)) == 0 {
		data = []byte(`{}`)
	}
	if !json.Valid(data) {
		http.Error(w, "bad request body", http.StatusBadRequest)
		return true
	}
	if err := s.personal.SaveDisplayPreference(r.Context(), domain.DisplayPreference{GatewayUserID: session.GatewayUserID, SyntheticUserID: session.SyntheticUserID, PreferenceID: parts[1], Client: client, PayloadJSON: string(data), UpdatedAt: time.Now().UTC()}); err != nil {
		s.noteUserDataWriteFailure(ex)
		http.Error(w, "display preferences unavailable", http.StatusInternalServerError)
		return true
	}
	writeRawJSON(w, http.StatusOK, data)
	return true
}

func (s *Server) handlePersonalFilteredItems(ex *proxyExchange) bool {
	if !queryHasPersonalFilter(ex.r.URL.Query()) {
		return false
	}
	s.writePersonalFilteredItems(ex)
	return true
}

func (s *Server) writePersonalFilteredItems(ex *proxyExchange) {
	w, r := ex.w, ex.r
	if ex.route.userID != "" && ex.route.userID != ex.session.SyntheticUserID {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	pq, err := parsePersonalQuery(ex.route, r.URL.Query())
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if !pq.matchesState(domain.PlaybackState{}) {
		s.writePositivePersonalItems(ex, pq)
		return
	}
	if len(pq.filters) > 0 {
		s.writeNegativePersonalItems(ex, pq)
		return
	}
	value, status, upstream, err := s.fetchBackendJSON(r.Context(), ex, ex.route.escapedRel, pq.backend.Encode())
	if err != nil {
		http.Error(w, "backend unavailable", http.StatusBadGateway)
		return
	}
	writeJSON(w, status, s.rewriteProxyJSON(r.Context(), ex.forUpstream(upstream), value))
}

func (s *Server) writeFilteredSessions(ex *proxyExchange) {
	w, r := ex.w, ex.r
	value, status, upstream, err := s.fetchBackendJSON(r.Context(), ex, ex.route.escapedRel, r.URL.RawQuery)
	if err != nil {
		http.Error(w, "backend unavailable", http.StatusBadGateway)
		return
	}
	deviceID := upstream.identity.WithDefaults().DeviceID
	if deviceID == "" {
		writeJSON(w, status, []any{})
		return
	}
	value = filterItemsValue(value, func(item map[string]any) bool {
		id, _ := stringField(item, "DeviceId")
		return id == deviceID
	})
	writeJSON(w, status, s.rewriteProxyJSON(r.Context(), ex.forUpstream(upstream), value))
}

func userItemsPath(syntheticID string) string {
	return "/Users/" + url.PathEscape(syntheticID) + "/Items"
}

func (s *Server) fetchBackendJSON(ctx context.Context, ex *proxyExchange, escapedRel, rawQuery string) (any, int, upstreamRequestSnapshot, error) {
	upstream, err := s.personalUpstreamSnapshot(ctx, ex.session)
	if err != nil {
		return nil, 0, upstreamRequestSnapshot{}, err
	}
	return s.fetchBackendJSONFrom(ctx, ex, upstream, escapedRel, rawQuery)
}

func (s *Server) personalUpstreamSnapshot(ctx context.Context, session *domain.Session) (upstreamRequestSnapshot, error) {
	runtime, err := s.upstreamAuth.Ensure(ctx)
	if err != nil {
		// Confirmed Ensure failure only; cancellation/deadline must not flip auth state.
		if ctx.Err() == nil {
			s.emitAuthUnavailable(session)
		}
		return upstreamRequestSnapshot{}, err
	}
	return upstreamRequestSnapshotFromRuntime(runtime)
}

func (s *Server) fetchBackendJSONFrom(ctx context.Context, ex *proxyExchange, upstream upstreamRequestSnapshot, escapedRel, rawQuery string) (any, int, upstreamRequestSnapshot, error) {
	result, err := s.doUpstreamWithRefresh(ctx, upstream, upstreamCall{
		build: func(up upstreamRequestSnapshot, _ bool) (*http.Request, error) {
			u, err := ex.responseRewriterFor(up).proxyURL(escapedRel, rawQuery)
			if err != nil {
				return nil, err
			}
			// The whole body is parsed and merged locally, so client Range and
			// conditional validator headers must not reach upstream.
			return s.newUpstreamRequest(ctx, http.MethodGet, u, nil, withoutConditionalHeaders(withoutRangeHeaders(ex.r.Header)), nil, up)
		},
		audit: ex.refreshAudit("after unauthorized response", escapedRel),
	})
	if err != nil {
		return nil, 0, result.upstream, err
	}
	resp, upstream := result.resp, result.upstream
	defer resp.Body.Close()
	data, err := decodeRewritableBody(resp, proxyJSONLimit)
	if err != nil {
		return nil, resp.StatusCode, upstream, err
	}
	var value any
	if err := decodeEmbyJSON(data, &value); err != nil {
		return nil, resp.StatusCode, upstream, err
	}
	return value, resp.StatusCode, upstream, nil
}

func (s *Server) stateForItem(ctx context.Context, session *domain.Session, itemID string) (*domain.PlaybackState, error) {
	state, err := s.personal.FindPlaybackState(ctx, session.GatewayUserID, itemID)
	if err == nil && state != nil {
		state.SyntheticUserID = session.SyntheticUserID
		return state, nil
	}
	if errors.Is(err, domain.ErrNotFound) {
		return &domain.PlaybackState{GatewayUserID: session.GatewayUserID, SyntheticUserID: session.SyntheticUserID, ItemID: itemID}, nil
	}
	if err == nil {
		return nil, fmt.Errorf("%w: find playback state returned nil", domain.ErrStoreUnavailable)
	}
	return nil, err
}

func (s *Server) fetchPlaybackStateMetadata(ex *proxyExchange, itemID string) map[string]any {
	value, status, _, err := s.fetchBackendJSON(ex.r.Context(), ex, userItemsPath(ex.session.SyntheticUserID)+"/"+url.PathEscape(itemID), "")
	if err != nil || status < 200 || status >= 300 {
		return nil
	}
	item, _ := value.(map[string]any)
	return item
}

func applyPlaybackStateEnrichment(state *domain.PlaybackState, item map[string]any) (string, bool) {
	if item == nil {
		return "", false
	}
	id, _ := stringField(item, "Id")
	itemType, _ := stringField(item, "Type")
	if id != "" && id != state.ItemID {
		return itemType, false
	}
	outcome := reconcileResolvedItem(state, item, true, time.Now().UTC())
	return itemType, id == state.ItemID && outcome == resolutionKeep
}

func applyUserDataBodyToState(body map[string]any, state *domain.PlaybackState, now time.Time) {
	if played, ok := boolField(body, "Played"); ok {
		if played && !state.Played {
			state.PlayCount++
			state.LastPlayedDate = &now
		}
		state.Played = played
	}
	ticks, hasPosition := int64Field(body, "PositionTicks")
	if !hasPosition {
		ticks, hasPosition = int64Field(body, "PlaybackPositionTicks")
	}
	if hasPosition {
		state.PlaybackPositionTicks = max(0, ticks)
		recomputePlayedPercentage(state)
	} else if percentage, ok := float64Field(body, "PlayedPercentage"); ok {
		state.PlayedPercentage = &percentage
	}
	if count, ok := int64Field(body, "PlayCount"); ok {
		state.PlayCount = int(count)
	}
	if favorite, ok := boolField(body, "IsFavorite"); ok {
		state.IsFavorite = favorite
	}
	if favorite, ok := boolField(body, "Favorite"); ok {
		state.IsFavorite = favorite
	}
	if likes, ok := boolField(body, "Likes"); ok {
		state.Likes = &likes
	}
}

func readJSONBody(r *http.Request, limit int64) (map[string]any, error) {
	data, err := io.ReadAll(http.MaxBytesReader(nilResponseWriter{}, r.Body, limit))
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]any{}, nil
	}
	var body map[string]any
	if err := decodeEmbyJSON(data, &body); err != nil {
		return nil, err
	}
	return body, nil
}

func userDataDTO(state *domain.PlaybackState) map[string]any {
	data := map[string]any{}
	applyPlaybackStateToUserData(data, state, nil, nil)
	return data
}

func requestLikes(r *http.Request) (bool, bool) {
	if raw := takeQueryValueFold(r.URL.Query(), "Likes"); raw != "" {
		v, err := strconv.ParseBool(raw)
		return v, err == nil
	}
	body, err := readJSONBody(r, 2<<20)
	if err != nil {
		return false, false
	}
	return boolField(body, "Likes")
}

func requestHide(r *http.Request) (bool, bool) {
	raw := strings.TrimSpace(takeQueryValueFold(r.URL.Query(), "Hide"))
	if raw == "" {
		return false, false
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, false
	}
	return v, true
}

func extractItems(value any) []map[string]any {
	if list, ok := value.([]any); ok {
		return mapsFromAnyList(list)
	}
	if obj, ok := value.(map[string]any); ok {
		if items, ok := obj["Items"].([]any); ok {
			return mapsFromAnyList(items)
		}
	}
	return nil
}

func mapsFromAnyList(list []any) []map[string]any {
	items := make([]map[string]any, 0, len(list))
	for _, item := range list {
		if m, ok := item.(map[string]any); ok {
			items = append(items, m)
		}
	}
	return items
}

func filterItemsValue(value any, keep func(map[string]any) bool) any {
	if list, ok := value.([]any); ok {
		filtered := make([]any, 0, len(list))
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok || keep(m) {
				filtered = append(filtered, item)
			}
		}
		return filtered
	}
	if obj, ok := value.(map[string]any); ok {
		items, ok := obj["Items"].([]any)
		if !ok {
			return value
		}
		filtered := make([]any, 0, len(items))
		for _, item := range items {
			m, ok := item.(map[string]any)
			if !ok || keep(m) {
				filtered = append(filtered, item)
			}
		}
		obj["Items"] = filtered
		obj["TotalRecordCount"] = len(filtered)
	}
	return value
}

func mergeItemMetadata(state *domain.PlaybackState, item map[string]any) {
	if v, ok := stringField(item, "Name"); ok {
		state.ItemName = v
	}
	if v, ok := stringField(item, "Type"); ok {
		state.ItemType = v
	}
	if v, ok := stringField(item, "SeriesId"); ok {
		state.SeriesID = v
	}
	if v, ok := stringField(item, "SeriesName"); ok {
		state.SeriesName = v
	}
	if v, ok := stringField(item, "SeasonId"); ok {
		state.SeasonID = v
	}
	if v, ok := int64Field(item, "IndexNumber"); ok {
		state.IndexNumber = int(v)
	}
	if v, ok := int64Field(item, "ParentIndexNumber"); ok {
		state.ParentIndexNumber = int(v)
	}
	if ticks, ok := int64Field(item, "RunTimeTicks"); ok && ticks > 0 {
		state.RunTimeTicks = ticks
	}
}

const fingerprintVersion = "v1:"
const fingerprintMaxLength = 255

func reconcileFingerprint(state *domain.PlaybackState, fingerprint string) (compatible, confirmed bool) {
	stored, incoming := storedFingerprintParts(state), fingerprintParts(fingerprint)
	compatible, confirmed = compareFingerprintParts(stored, incoming)
	if !compatible {
		return false, false
	}
	if state.OrphanedAt != nil && !confirmed {
		incoming = nil
	}
	confirmed = confirmed || (len(stored) == 0 && len(incoming) > 0)
	keys := append([]string{"type", "seriesid", "path"}, slices.Sorted(maps.Keys(incoming))...)
	for _, key := range keys {
		value, previous := incoming.Get(key), stored.Get(key)
		if value == "" || value == previous {
			continue
		}
		stored.Set(key, value)
		if len(fingerprintVersion)+len(stored.Encode()) <= fingerprintMaxLength {
			continue
		}
		if previous != "" {
			stored.Set(key, previous)
		} else {
			stored.Del(key)
		}
	}
	if encoded := fingerprintVersion + stored.Encode(); len(stored) > 0 && len(encoded) <= fingerprintMaxLength {
		state.Fingerprint = encoded
	}
	return compatible, confirmed
}

func itemFingerprint(item map[string]any) string {
	parts := url.Values{}
	if kind, ok := stringField(item, "Type"); ok {
		parts.Set("type", strings.ToLower(kind))
	}
	if seriesID, ok := stringField(item, "SeriesId"); ok {
		parts.Set("seriesid", seriesID)
	}
	if path, ok := stringField(item, "Path"); ok {
		parts.Set("path", identityDigest(path))
	}
	providers, _ := mapField(item, "ProviderIds")
	for _, name := range slices.Sorted(maps.Keys(providers)) {
		if id, ok := providers[name].(string); ok && id != "" && name != "" {
			parts.Set("provider."+strings.ToLower(name), identityDigest(id))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return fingerprintVersion + parts.Encode()
}

func identityDigest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return base64.RawURLEncoding.EncodeToString(sum[:16])
}

func fingerprintsCompatible(a, b string) bool {
	compatible, _ := compareFingerprintParts(fingerprintParts(a), fingerprintParts(b))
	return compatible
}

func compareFingerprintParts(stored, incoming url.Values) (compatible, confirmed bool) {
	var pathMatch, pathConflict, providerMatch, providerConflict bool
	complete := len(stored) > 0
	for key := range stored {
		current := incoming.Get(key)
		if current == "" {
			complete = false
			continue
		}
		match := current == stored.Get(key)
		switch {
		case key == "path":
			pathMatch, pathConflict = match, !match
		case strings.HasPrefix(key, "provider."):
			providerMatch = providerMatch || match
			providerConflict = providerConflict || !match
		case !match:
			return false, false
		}
	}
	if (pathConflict && !providerMatch) || (providerConflict && !pathMatch) {
		return false, false
	}
	return true, pathMatch || providerMatch || complete
}

func storedFingerprintParts(state *domain.PlaybackState) url.Values {
	parts := fingerprintParts(state.Fingerprint)
	legacy := !strings.HasPrefix(state.Fingerprint, fingerprintVersion)
	if legacy {
		if _, title, ok := strings.Cut("|"+state.Fingerprint, "|name="); ok && title == state.ItemName {
			parts.Del("seriesid")
		}
	}
	if state.SeriesID != "" && (legacy || !parts.Has("seriesid")) {
		parts.Set("seriesid", state.SeriesID)
	}
	if state.ItemType != "" && !parts.Has("type") {
		parts.Set("type", strings.ToLower(state.ItemType))
	}
	return parts
}

func fingerprintParts(fingerprint string) url.Values {
	if encoded, ok := strings.CutPrefix(fingerprint, fingerprintVersion); ok {
		parts, _ := url.ParseQuery(encoded)
		return parts
	}
	parts := url.Values{}
	first, _, _ := strings.Cut(fingerprint, "|")
	if kind, ok := strings.CutPrefix(first, "type="); ok && kind != "" {
		parts.Set("type", strings.ToLower(kind))
	}
	last := fingerprint[strings.LastIndex(fingerprint, "|")+1:]
	if seriesID, ok := strings.CutPrefix(last, "seriesid="); ok && seriesID != "" {
		parts.Set("seriesid", seriesID)
	}
	return parts
}

func splitFilterValues(values []string) []string {
	filters := []string{}
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				filters = append(filters, part)
			}
		}
	}
	return filters
}

func queryHasPersonalFilter(q url.Values, names ...string) bool {
	matches := func(key string) bool {
		name := canonicalPersonalFilter(key)
		return name != "" && (len(names) == 0 || slices.Contains(names, name))
	}
	for key, values := range q {
		if matches(key) || (strings.EqualFold(key, "Filters") && slices.ContainsFunc(splitFilterValues(values), matches)) {
			return true
		}
	}
	return false
}

func playbackStateIDs(states []domain.PlaybackState) []string {
	ids := make([]string, 0, len(states))
	for _, state := range states {
		if state.ItemID != "" {
			ids = append(ids, state.ItemID)
		}
	}
	return ids
}

func playbackStateSet(states []domain.PlaybackState) map[string]bool {
	set := map[string]bool{}
	for _, state := range states {
		if state.ItemID != "" {
			set[state.ItemID] = true
		}
	}
	return set
}

func stateRecency(state domain.PlaybackState) time.Time {
	if state.LastPlayedDate != nil {
		return *state.LastPlayedDate
	}
	if state.Played || state.PlaybackPositionTicks > 0 {
		return state.UpdatedAt
	}
	return time.Time{}
}

func intQuery(q url.Values, name string, fallback int) int {
	v, err := strconv.Atoi(q.Get(name))
	if err != nil {
		return fallback
	}
	return v
}

func cloneQuery(q url.Values) url.Values {
	cloned := url.Values{}
	for k, vals := range q {
		cloned[k] = append([]string(nil), vals...)
	}
	return cloned
}

func floatPtr(v float64) *float64 {
	return &v
}

func writeRawJSON(w http.ResponseWriter, status int, data []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}
