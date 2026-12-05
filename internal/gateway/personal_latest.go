package gateway

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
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
		states, err := s.store.ListPlaybackStates(ctx, session.GatewayUserID, PlaybackStateFilter{Played: &played})
		if err != nil {
			writePersonalError(w, "latest unavailable", fmt.Errorf("%w: load played items: %w", ErrStoreUnavailable, err))
			return
		}
		playedSet = playbackStateSet(states)
	}
	status := http.StatusOK
	items := []any{}
	for requestLimit := limit; requestLimit <= latestBackfillLimit; requestLimit *= 3 {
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
		status = backendStatus
		learnChildCountsFromItems(ctx, s.store, session, extracted)
		kept := make([]any, 0, limit)
		for _, item := range extracted {
			id, _ := stringField(item, "Id")
			if id != "" && playedSet[id] {
				continue
			}
			value, err := s.rewriteAndOverlayJSON(ctx, ex.forUpstream(upstream), item)
			if err != nil {
				writePersonalError(w, "latest unavailable", fmt.Errorf("%w: overlay latest item: %w", ErrStoreUnavailable, err))
				return
			}
			rewritten := value.(map[string]any)
			if len(pq.filters) > 0 {
				data, _ := mapField(rewritten, "UserData")
				played, _ := boolField(data, "Played")
				if id == "" || !pq.matchesState(PlaybackState{Played: played}) {
					continue
				}
			}
			kept = append(kept, rewritten)
			if len(kept) >= limit {
				break
			}
		}
		items = kept
		if len(items) >= limit || len(extracted) < requestLimit {
			break
		}
	}
	writeJSON(w, status, items)
}
