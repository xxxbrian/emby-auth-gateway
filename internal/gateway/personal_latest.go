package gateway

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

func (s *Server) writeLatestItems(ex *proxyExchange) {
	w, r, session := ex.w, ex.r, ex.session
	ctx := r.Context()
	pq, err := parsePersonalQuery(ex.route, r.URL.Query())
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if slices.ContainsFunc(pq.filters, func(filter personalFilter) bool { return filter.name != "IsPlayed" }) {
		http.Error(w, "unsupported personal filter path", http.StatusBadRequest)
		return
	}
	q := pq.backend
	takeQueryValuesFold(q, "Limit")
	limit := pq.page.limit
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, latestBackfillLimit)
	played := true
	var playedSet map[string]bool
	if len(pq.filters) == 0 {
		states, err := s.personal.ListPlaybackStates(ctx, session.GatewayUserID, domain.PlaybackStateFilter{Played: &played})
		if err != nil {
			writePersonalError(w, "latest unavailable", fmt.Errorf("%w: load played items: %w", domain.ErrStoreUnavailable, err))
			return
		}
		playedSet = playbackStateSet(states)
	}
	states := map[string]*domain.PlaybackState{}
	counts := newPageChildCounts()
	for requestLimit := limit; ; requestLimit = min(requestLimit*3, latestBackfillLimit) {
		q.Set("Limit", strconv.Itoa(requestLimit))
		value, backendStatus, upstream, err := s.fetchBackendJSON(ctx, ex, ex.route.escapedRel, q.Encode())
		if err != nil {
			writePersonalError(w, "latest unavailable", err)
			return
		}
		extracted := extractItems(value)
		if backendStatus < 200 || backendStatus >= 300 || extracted == nil {
			writePersonalError(w, "latest unavailable", errPersonalUpstream)
			return
		}
		candidates := slices.DeleteFunc(extracted, func(item map[string]any) bool {
			id, _ := stringField(item, "Id")
			return playedSet[id]
		})
		if len(pq.filters) == 0 {
			candidates = candidates[:min(limit, len(candidates))]
		}
		entries, err := s.reconcilePageItems(ctx, ex.forUpstream(upstream), candidates, states)
		if err != nil {
			writePersonalError(w, "latest unavailable", fmt.Errorf("%w: load latest playback state: %w", domain.ErrStoreUnavailable, err))
			return
		}
		items := resolvedItemMaps(entries)
		aggregates, err := s.aggregatesForItems(ctx, ex, items)
		if err != nil {
			writePersonalError(w, "latest unavailable", err)
			return
		}
		if len(pq.filters) > 0 {
			if err := counts.resolveMembership(ctx, ex.forUpstream(upstream), items, aggregates, true); err != nil {
				writePersonalError(w, "latest unavailable", err)
				return
			}
			entries = slices.DeleteFunc(entries, func(entry resolvedItem) bool {
				id, _ := stringField(entry.item, "Id")
				played := entry.state != nil && entry.state.Played
				if aggregate := aggregateForItem(entry.item, id, aggregates); aggregate != nil && aggregate.KnownItemCount > 0 {
					total := counts.episodeTotal(entry.item)
					played = total > 0 && aggregate.PlayedCount >= total
				}
				return id == "" || !pq.matchesState(domain.PlaybackState{Played: played})
			})
		}
		if len(entries) >= limit || len(extracted) < requestLimit || requestLimit == latestBackfillLimit {
			entries = entries[:min(limit, len(entries))]
			counts.apply(ctx, ex, resolvedItemMaps(entries), &aggregates, true)
			counts.save(ctx, s.personal)
			writeJSON(w, backendStatus, s.rewritePersonalPage(ctx, ex, entries, aggregates))
			return
		}
	}
}
