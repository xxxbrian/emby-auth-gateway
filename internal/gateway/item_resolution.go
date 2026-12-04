package gateway

import (
	"cmp"
	"context"
	"time"
)

type resolutionOutcome int

const (
	resolutionMissing resolutionOutcome = iota
	resolutionFingerprintMismatch
	resolutionKeep
	resolutionUnconfirmed
)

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
	state.LastSeenAt = &now
	mergeItemMetadata(state, item)
	return resolutionKeep
}

func (s *Server) reconcileReadState(ctx context.Context, state *PlaybackState, item map[string]any, present bool, now time.Time) (resolutionOutcome, error) {
	return s.reconcileReadStateIf(ctx, state, item, present, now, PlaybackState.ItemResolutionChangedFrom)
}

func (s *Server) reconcileReadStateIf(ctx context.Context, state *PlaybackState, item map[string]any, present bool, now time.Time, changed func(PlaybackState, PlaybackState) bool) (resolutionOutcome, error) {
	preview := *state
	outcome := reconcileResolvedItem(&preview, item, present, now)
	if changed(preview, *state) {
		*state = preview
		current, err := s.store.UpdatePlaybackState(ctx, state.GatewayUserID, state.ItemID, func(current *PlaybackState) {
			resolved := *current
			outcome = reconcileResolvedItem(&resolved, item, present, now)
			if changed(resolved, *current) {
				resolved.SyntheticUserID = cmp.Or(resolved.SyntheticUserID, state.SyntheticUserID)
				*current = resolved
			}
		})
		if err == nil {
			*state = *current
		}
		return outcome, err
	}
	return outcome, nil
}
