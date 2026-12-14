package gateway

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

func (s *Server) writeResumeItems(ex *proxyExchange) {
	w, r, session := ex.w, ex.r, ex.session
	query := resolutionQueryKeys(r.URL.Query())
	if queryHasPersonalFilter(query, "Likes", "Dislikes", "IsFavoriteOrLikes") {
		http.Error(w, "unsupported personal filter path", http.StatusBadRequest)
		return
	}
	resumable := true
	filter := domain.PlaybackStateFilter{Resumable: &resumable, IncludeOrphaned: true}
	lookup := filter
	lookup.IncludeNextUpCandidates = resumeIncludesNextUp(query)
	// Share one budget across local candidate reads, catalog scans, and
	// pagination retries. Saved progress uses the full request lifetime.
	ctx := r.Context()
	if lookup.IncludeNextUpCandidates {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	states, err := s.personal.ListPlaybackStates(ctx, session.GatewayUserID, lookup)
	if err != nil && ctx.Err() != nil && r.Context().Err() == nil {
		states, err = s.personal.ListPlaybackStates(r.Context(), session.GatewayUserID, filter)
	}
	if err != nil {
		http.Error(w, "resume unavailable", http.StatusInternalServerError)
		return
	}
	progress := states
	hasFinishedEpisode := false
	if lookup.IncludeNextUpCandidates {
		progress = nil
		for i := range states {
			if states[i].IsResumable() {
				progress = append(progress, states[i])
			} else if nextUpActive(&states[i]) {
				hasFinishedEpisode = true
			}
		}
	}
	slices.SortStableFunc(progress, func(a, b domain.PlaybackState) int {
		return stateRecency(b).Compare(stateRecency(a))
	})
	page := localPageFromQuery(query)
	var next []resolvedItem
	paged, total, err := s.resolveCandidatePage(ex, page, itemResolutionRequest{
		ids:         playbackStateIDs(progress),
		query:       query,
		preloaded:   playbackStatesByID(progress),
		stateFilter: filter,
		match: func(item map[string]any) bool {
			return itemMatchesResolutionQuery(item, query)
		},
	}, func(entries []resolvedItem) ([]resolvedItem, int, error) {
		entries = slices.Clone(entries)
		slices.SortStableFunc(entries, func(left, right resolvedItem) int {
			return stateRecency(*right.state).Compare(stateRecency(*left.state))
		})
		seenSeries := map[string]bool{}
		entries = slices.DeleteFunc(entries, func(entry resolvedItem) bool {
			if entry.outcome != resolutionKeep || !entry.state.IsResumable() {
				return true
			}
			seriesID, _ := stringField(entry.item, "SeriesId")
			if seriesID != "" && seenSeries[seriesID] {
				return true
			}
			seenSeries[seriesID] = true
			return false
		})
		if !hasFinishedEpisode {
			window, total := pageSlice(entries, page)
			return window, total, nil
		}
		var total int
		next, entries, total = s.nextUpPage(ctx, ex, query, states, page, entries)
		return entries, total, nil
	})
	if err != nil {
		writePersonalError(w, "resume unavailable", err)
		return
	}
	if len(next) > 0 {
		for i := range paged {
			paged[i].recency = stateRecency(*paged[i].state)
		}
		paged = append(paged, next...)
		slices.SortStableFunc(paged, func(a, b resolvedItem) int { return b.recency.Compare(a.recency) })
	}
	s.writeCandidatePage(ex, page, paged, total, newPageChildCounts(), domain.PlaybackAggregates{})
}

func resumeIncludesNextUp(query url.Values) bool {
	if raw := strings.TrimSpace(firstQueryValueFold(query, "IncludeNextUp")); raw != "" {
		if enabled, err := strconv.ParseBool(raw); err == nil && !enabled {
			return false
		}
	}
	return matchesResolutionTypes("Video", "Episode", query)
}

// A resumable episode takes precedence over a recommendation for the same show.
func resumeNextUpSeries(series []string, progress []resolvedItem, only string, states map[string]*domain.PlaybackState) []string {
	seen := make(map[string]bool, len(progress))
	for _, entry := range progress {
		seen[entry.state.SeriesID] = true
	}
	return slices.DeleteFunc(series, func(id string) bool {
		state := states[id]
		return seen[id] || (only != "" && only != id) || (state != nil && state.HideFromResume)
	})
}

func (s *Server) resumeRecommendations(ctx context.Context, ex *proxyExchange, query url.Values, next []nextUpResult, states map[string]*domain.PlaybackState) ([]nextUpResult, upstreamRequestSnapshot) {
	next = slices.DeleteFunc(next, func(result nextUpResult) bool {
		id, _ := stringField(result.item, "Id")
		seasonID, _ := stringField(result.item, "SeasonId")
		if season := states[seasonID]; season != nil && season.HideFromResume {
			return true
		}
		state := states[id]
		return state != nil && (state.HideFromResume || state.IsResumable())
	})
	if !hasRestrictiveScope(query) {
		return next, ex.upstream
	}
	// Shows/{id}/Episodes can ignore library filters. Confirm membership
	// through the same scoped Items lookup used for unfinished items.
	parent := strings.TrimSpace(query.Get("ParentId"))
	allowed := make(map[string]bool, len(next))
	var ids []string
	for _, candidate := range next {
		id, _ := stringField(candidate.item, "Id")
		season, _ := stringField(candidate.item, "SeasonId")
		if parent != "" && (parent == candidate.seriesID || parent == season) {
			allowed[id] = true
		} else {
			ids = append(ids, id)
		}
	}
	membership := queryForBackendMembership(queryForIDResolution(query, true))
	for batch := range slices.Chunk(ids, personalIDBatchLimit) {
		resolved, err := s.fetchIDResolutionBatch(ctx, ex, ex.upstream, membership, batch)
		if resolved.upstream != ex.upstream {
			return nil, resolved.upstream
		}
		if err == nil {
			for id := range resolvedItemsByID(resolved.items) {
				allowed[id] = true
			}
		}
	}
	return slices.DeleteFunc(next, func(result nextUpResult) bool {
		id, _ := stringField(result.item, "Id")
		return !allowed[id]
	}), ex.upstream
}

// Both inputs are ordered by activity. Split the combined window before fetching
// the requested fields so neither list has to hydrate off-page entries.
func splitResumePage(progress []resolvedItem, next []nextUpResult, page localPage) ([]nextUpResult, []resolvedItem, int) {
	if len(progress) == 0 {
		window, total := pageSlice(next, page)
		return window, nil, total
	}
	total := len(progress) + len(next)
	i, j := 0, 0
	advance := func(n int) {
		for range n {
			if i < len(progress) && (j == len(next) || !stateRecency(*progress[i].state).Before(next[j].recency)) {
				i++
			} else {
				j++
			}
		}
	}
	advance(min(total, page.start))
	startProgress, startNext := i, j
	remaining := total - i - j
	if page.limit > 0 {
		remaining = min(remaining, page.limit)
	}
	advance(remaining)
	return next[startNext:j], progress[startProgress:i], total
}
