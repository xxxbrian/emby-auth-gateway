package gateway

import (
	"net/http"
	"sort"
)

func (s *Server) writeResumeItems(ex *proxyExchange) {
	w, r, session := ex.w, ex.r, ex.session
	if queryHasPersonalFilter(r.URL.Query(), "Likes", "Dislikes", "IsFavoriteOrLikes") {
		http.Error(w, "unsupported personal filter path", http.StatusBadRequest)
		return
	}
	resumable := true
	states, err := s.store.ListPlaybackStates(r.Context(), session.GatewayUserID, PlaybackStateFilter{Resumable: &resumable, IncludeOrphaned: true})
	if err != nil {
		http.Error(w, "resume unavailable", http.StatusInternalServerError)
		return
	}
	sort.SliceStable(states, func(i, j int) bool {
		return stateRecency(states[i]).After(stateRecency(states[j]))
	})
	requestQuery := resolutionQueryKeys(r.URL.Query())
	resolved, err := s.resolveItemsByID(r.Context(), ex, itemResolutionRequest{
		ids:              playbackStateIDs(states),
		query:            requestQuery,
		includeScope:     true,
		learnChildCounts: true,
		match: func(item map[string]any) bool {
			return itemMatchesResolutionQuery(item, requestQuery)
		},
	})
	if err != nil {
		writePersonalError(w, "resume unavailable", err)
		return
	}
	items := make([]any, 0, len(resolved))
	for _, entry := range resolved {
		if !entry.state.IsResumable() {
			continue
		}
		rewritten := s.rewriteProxyJSON(r.Context(), ex.forUpstream(entry.upstream), entry.item)
		if m, ok := rewritten.(map[string]any); ok {
			items = append(items, m)
		}
	}
	items = groupResumeItems(items)
	page := localPageFromQuery(r.URL.Query())
	paged, total := pageSlice(items, page)
	writeJSON(w, http.StatusOK, map[string]any{"Items": paged, "TotalRecordCount": total, "StartIndex": page.start})
}

func groupResumeItems(items []any) []any {
	grouped := make([]any, 0, len(items))
	seenSeries := map[string]bool{}
	for _, item := range items {
		if m, ok := item.(map[string]any); ok {
			if seriesID, _ := stringField(m, "SeriesId"); seriesID != "" {
				if seenSeries[seriesID] {
					continue
				}
				seenSeries[seriesID] = true
			}
		}
		grouped = append(grouped, item)
	}
	return grouped
}
