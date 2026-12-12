package gateway

import (
	"net/http"
	"slices"
	"sort"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

func (s *Server) writeResumeItems(ex *proxyExchange) {
	w, r, session := ex.w, ex.r, ex.session
	if queryHasPersonalFilter(r.URL.Query(), "Likes", "Dislikes", "IsFavoriteOrLikes") {
		http.Error(w, "unsupported personal filter path", http.StatusBadRequest)
		return
	}
	resumable := true
	filter := domain.PlaybackStateFilter{Resumable: &resumable, IncludeOrphaned: true}
	states, err := s.personal.ListPlaybackStates(r.Context(), session.GatewayUserID, filter)
	if err != nil {
		http.Error(w, "resume unavailable", http.StatusInternalServerError)
		return
	}
	sort.SliceStable(states, func(i, j int) bool {
		return stateRecency(states[i]).After(stateRecency(states[j]))
	})
	requestQuery := resolutionQueryKeys(r.URL.Query())
	page := localPageFromQuery(r.URL.Query())
	paged, total, err := s.resolveCandidatePage(ex, page, itemResolutionRequest{
		ids:         playbackStateIDs(states),
		query:       requestQuery,
		preloaded:   playbackStatesByID(states),
		stateFilter: filter,
		match: func(item map[string]any) bool {
			return itemMatchesResolutionQuery(item, requestQuery)
		},
	}, func(entries []resolvedItem) ([]resolvedItem, error) {
		entries = slices.Clone(entries)
		slices.SortStableFunc(entries, func(left, right resolvedItem) int {
			return stateRecency(*right.state).Compare(stateRecency(*left.state))
		})
		seenSeries := map[string]bool{}
		return slices.DeleteFunc(entries, func(entry resolvedItem) bool {
			if entry.outcome != resolutionKeep || !entry.state.IsResumable() {
				return true
			}
			seriesID, _ := stringField(entry.item, "SeriesId")
			if seriesID != "" && seenSeries[seriesID] {
				return true
			}
			seenSeries[seriesID] = true
			return false
		}), nil
	})
	if err != nil {
		writePersonalError(w, "resume unavailable", err)
		return
	}
	s.writeCandidatePage(ex, page, paged, total, newPageChildCounts(), domain.PlaybackAggregates{})
}
