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
	page := localPageFromQuery(r.URL.Query())
	byID := playbackStatesByID(states)
	seenSeries := map[string]bool{}
	resolved, remaining, err := s.resolveCandidatePage(r.Context(), ex, page, itemResolutionRequest{
		ids:          playbackStateIDs(states),
		query:        requestQuery,
		includeScope: true,
		preloaded:    byID,
		match: func(item map[string]any) bool {
			return itemMatchesResolutionQuery(item, requestQuery)
		},
	}, func(entries []resolvedItem) ([]resolvedItem, error) {
		grouped := entries[:0]
		for _, entry := range entries {
			seriesID, _ := stringField(entry.item, "SeriesId")
			if !entry.state.IsResumable() || (seriesID != "" && seenSeries[seriesID]) {
				continue
			}
			seenSeries[seriesID] = true
			grouped = append(grouped, entry)
		}
		return grouped, nil
	})
	if err != nil {
		writePersonalError(w, "resume unavailable", err)
		return
	}
	paged, total := pageSlice(resolved, page)
	for _, id := range remaining {
		seriesID := byID[id].SeriesID
		if seriesID == "" || !seenSeries[seriesID] {
			total++
			seenSeries[seriesID] = true
		}
	}
	counts := newPageChildCounts()
	aggregates, err := s.personalPageAggregates(r.Context(), ex, paged, counts, true)
	if err != nil {
		s.noteOverlayFailure(r.Context(), ex)
	}
	counts.save(r.Context(), s.store)
	items := s.rewritePersonalPage(r.Context(), ex, paged, aggregates)
	writeJSON(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": total, "StartIndex": page.start})
}
