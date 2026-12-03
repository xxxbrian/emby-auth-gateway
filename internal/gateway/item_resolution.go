package gateway

import (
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
	fingerprint := itemFingerprint(item)
	compatible, confirmed := compareFingerprintParts(storedFingerprintParts(state), fingerprintParts(fingerprint))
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
	mergeFingerprint(state, fingerprint)
	mergeItemMetadata(state, item)
	return resolutionKeep
}

func (s *Server) reconcileReadState(ctx context.Context, state *PlaybackState, item map[string]any, present bool, now time.Time) (resolutionOutcome, error) {
	before := *state
	outcome := reconcileResolvedItem(state, item, present, now)
	if state.ItemResolutionChangedFrom(before) {
		return outcome, s.store.SavePlaybackResolution(ctx, *state)
	}
	return outcome, nil
}
