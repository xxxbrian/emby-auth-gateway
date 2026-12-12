package gateway

import (
	"bytes"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
)

func (s *Server) recordPlaybackRequest(ex *proxyExchange) error {
	r, session := ex.r, ex.session
	var data []byte
	if r.Body != nil {
		var err error
		data, err = io.ReadAll(http.MaxBytesReader(nilResponseWriter{}, r.Body, 10<<20))
		r.Body = io.NopCloser(bytes.NewReader(data))
		if err != nil {
			return fmt.Errorf("%w: read playback body: %w", domain.ErrBadRequest, err)
		}
	}
	details := playbackDetailsFromRequest(r, data)
	if details.ItemID == "" {
		return nil
	}
	key := playbackGuardKey{GatewayTokenHash: session.GatewayTokenHash, ItemID: details.ItemID}
	if active, auditEligible := s.playbackGuards.suppress(key); active {
		if auditEligible {
			ex.audit(r.Context(), "playback_report_suppressed", "playback report suppressed after concurrent playback denial", http.StatusNoContent)
		}
		return nil
	}
	eventName := ex.route.playbackEvent
	s.noteWebSubtitlePlayback(ex, details.PlaySessionID)
	audioPlayID, audioPaused, upstreamPlayback := s.noteAudioPlayback(ex, details)
	paused := audioPaused
	if audioPlayID == "" && details.IsPaused != nil {
		paused = *details.IsPaused
	}
	sourceRef := s.localMediaSource(r.Context())
	if audioPlayID != "" && s.cfg.Transcoder != nil {
		sourceRef = s.cfg.Transcoder.SourceRef(session.GatewayTokenHash, audioPlayID)
	}
	s.emit(observe.Event{
		Kind:             observe.KindPlayback,
		Outcome:          observe.OutcomeOK,
		UserID:           session.GatewayUserID,
		Username:         session.GatewayUsername,
		SessionID:        session.GatewayTokenHash,
		Device:           session.Device,
		ItemID:           details.ItemID,
		SourceRef:        sourceRef,
		ItemName:         details.ItemName,
		PositionTicks:    details.PositionTicks,
		PlaybackEvent:    eventName,
		PlaySessionID:    audioPlayID,
		UpstreamPlayback: upstreamPlayback,
		IsPaused:         paused,
		PlayMethod:       details.PlayMethod,
		RunTimeTicks:     max(0, details.RunTimeTicks),
	})
	now := time.Now().UTC()
	var metadata map[string]any
	if eventName == "stopped" {
		preview, err := s.stateForItem(r.Context(), session, details.ItemID)
		if err != nil {
			return err
		}
		if applyPlaybackReportMetadata(preview, details, now) && (preview.RunTimeTicks <= 0 || playbackStateNeedsMetadata(preview)) {
			metadata = s.fetchPlaybackStateMetadata(ex, details.ItemID)
		}
	}
	_, err := s.personal.UpdatePlaybackState(r.Context(), session.GatewayUserID, details.ItemID, func(state *domain.PlaybackState) {
		if applyPlaybackReportMetadata(state, details, now) {
			state.SyntheticUserID = session.SyntheticUserID
			s.applyPlaybackReportState(state, details, eventName, metadata, time.Now().UTC())
		}
	})
	return err
}

func applyPlaybackReportMetadata(state *domain.PlaybackState, details playbackDetails, now time.Time) bool {
	compatible, confirmed := reconcileFingerprint(state, details.Fingerprint)
	if !compatible {
		return false
	}
	if confirmed {
		state.OrphanedAt = nil
		state.LastSeenAt = &now
	}
	if details.ItemName != "" {
		state.ItemName = details.ItemName
	}
	if state.OrphanedAt == nil && details.ItemType != "" {
		state.ItemType = details.ItemType
	}
	if state.OrphanedAt == nil && details.SeriesID != "" {
		state.SeriesID = details.SeriesID
	}
	if details.SeriesName != "" {
		state.SeriesName = details.SeriesName
	}
	if details.SeasonID != "" {
		state.SeasonID = details.SeasonID
	}
	if details.HasIndexNumber {
		state.IndexNumber = details.IndexNumber
	}
	if details.HasParentIndexNumber {
		state.ParentIndexNumber = details.ParentIndexNumber
	}
	if details.HasRunTimeTicks {
		state.RunTimeTicks = details.RunTimeTicks
	}
	return true
}

func (s *Server) applyPlaybackReportState(state *domain.PlaybackState, details playbackDetails, eventName string, metadata map[string]any, now time.Time) {
	if details.HasPositionTicks {
		state.PlaybackPositionTicks = max(0, details.PositionTicks)
	}
	if eventName == "stopped" {
		if state.RunTimeTicks <= 0 || playbackStateNeedsMetadata(state) {
			applyPlaybackStateEnrichment(state, metadata)
		}
		applyStoppedPlaybackState(state, now, s.resumePolicyForState(state))
	} else {
		state.LastPlayedDate = &now
		state.HideFromResume = false
		if details.HasPositionTicks || (details.HasRunTimeTicks && state.PlaybackPositionTicks > 0) {
			recomputePlayedPercentage(state)
		} else if details.PlayedPercentage != nil {
			state.PlayedPercentage = details.PlayedPercentage
		}
	}
	state.UpdatedAt = now
}

func playbackStateNeedsMetadata(state *domain.PlaybackState) bool {
	if state == nil {
		return false
	}
	if strings.TrimSpace(state.ItemName) == "" || strings.TrimSpace(state.ItemType) == "" {
		return true
	}
	if strings.EqualFold(state.ItemType, "Episode") && strings.TrimSpace(state.SeriesID) == "" {
		return true
	}
	return false
}

func playbackDetailsFromRequest(r *http.Request, data []byte) playbackDetails {
	query := playbackDetailsFromValues(r.URL.Query())
	if len(bytes.TrimSpace(data)) == 0 {
		return query
	}
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct == "application/x-www-form-urlencoded" {
		if values, err := url.ParseQuery(string(data)); err == nil {
			return mergePlaybackDetails(playbackDetailsFromValues(values), query)
		}
	}
	if ct == "" || isJSONContentType(ct) || looksLikeJSON(data) {
		var body map[string]any
		if err := decodeEmbyJSON(data, &body); err == nil {
			return mergePlaybackDetails(playbackDetailsFromJSON(body), query)
		}
	}
	return query
}

func mergePlaybackDetails(details, queryDetails playbackDetails) playbackDetails {
	if details.ItemID == "" {
		details.ItemID = queryDetails.ItemID
	}
	if details.PlaySessionID == "" {
		details.PlaySessionID = queryDetails.PlaySessionID
	}
	if details.PlayMethod == "" {
		details.PlayMethod = queryDetails.PlayMethod
	}
	if details.IsPaused == nil {
		details.IsPaused = queryDetails.IsPaused
	}
	if !details.HasPositionTicks && queryDetails.HasPositionTicks {
		details.PositionTicks = queryDetails.PositionTicks
		details.HasPositionTicks = true
	}
	if !details.HasRunTimeTicks && queryDetails.HasRunTimeTicks {
		details.RunTimeTicks = queryDetails.RunTimeTicks
		details.HasRunTimeTicks = true
	}
	if details.Played == nil && queryDetails.Played != nil {
		details.Played = queryDetails.Played
	}
	if details.PlayedPercentage == nil && queryDetails.PlayedPercentage != nil {
		details.PlayedPercentage = queryDetails.PlayedPercentage
	}
	return details
}

type playbackDetails struct {
	ItemID               string
	PlaySessionID        string
	PlayMethod           string
	IsPaused             *bool
	PositionTicks        int64
	HasPositionTicks     bool
	Played               *bool
	PlayedPercentage     *float64
	ItemName             string
	ItemType             string
	SeriesID             string
	SeriesName           string
	SeasonID             string
	IndexNumber          int
	ParentIndexNumber    int
	RunTimeTicks         int64
	HasIndexNumber       bool
	HasParentIndexNumber bool
	HasRunTimeTicks      bool
	Fingerprint          string
}

func playbackDetailsFromJSON(obj map[string]any) playbackDetails {
	details := playbackDetails{}
	if itemID, ok := stringField(obj, "ItemId"); ok {
		details.ItemID = itemID
	} else if item, ok := mapField(obj, "Item"); ok {
		details.ItemID, _ = stringField(item, "Id")
	}
	details.PlaySessionID, _ = stringField(obj, "PlaySessionId")
	if method, ok := stringField(obj, "PlayMethod"); ok {
		details.PlayMethod = normalizePlayMethod(method)
	}
	if paused, ok := boolField(obj, "IsPaused"); ok {
		details.IsPaused = &paused
	}
	if item, ok := mapField(obj, "Item"); ok {
		details.ItemName, _ = stringField(item, "Name")
		details.ItemType, _ = stringField(item, "Type")
		details.SeriesID, _ = stringField(item, "SeriesId")
		details.SeriesName, _ = stringField(item, "SeriesName")
		details.SeasonID, _ = stringField(item, "SeasonId")
		if v, ok := int64Field(item, "IndexNumber"); ok {
			details.IndexNumber = int(v)
			details.HasIndexNumber = true
		}
		if v, ok := int64Field(item, "ParentIndexNumber"); ok {
			details.ParentIndexNumber = int(v)
			details.HasParentIndexNumber = true
		}
		if ticks, ok := int64Field(item, "RunTimeTicks"); ok && ticks > 0 {
			details.RunTimeTicks = ticks
			details.HasRunTimeTicks = true
		}
		details.Fingerprint = itemFingerprint(item)
	}
	if ticks, ok := int64Field(obj, "PositionTicks"); ok {
		details.PositionTicks = ticks
		details.HasPositionTicks = true
	} else if ticks, ok := int64Field(obj, "PlaybackPositionTicks"); ok {
		details.PositionTicks = ticks
		details.HasPositionTicks = true
	}
	if ticks, ok := int64Field(obj, "RunTimeTicks"); ok && ticks > 0 && !details.HasRunTimeTicks {
		details.RunTimeTicks = ticks
		details.HasRunTimeTicks = true
	}
	if played, ok := boolField(obj, "Played"); ok {
		details.Played = &played
	}
	if percentage, ok := float64Field(obj, "PlayedPercentage"); ok {
		details.PlayedPercentage = &percentage
	}
	return details
}

func playbackDetailsFromValues(values url.Values) playbackDetails {
	details := playbackDetails{}
	details.ItemID = firstValue(values, "ItemId", "ItemID", "Item.Id", "Id")
	details.PlaySessionID = firstValue(values, "PlaySessionId", "PlaySessionID")
	details.PlayMethod = normalizePlayMethod(firstValue(values, "PlayMethod"))
	if paused, ok := boolValue(values, "IsPaused"); ok {
		details.IsPaused = &paused
	}
	if ticks, ok := int64Value(values, "PositionTicks", "PlaybackPositionTicks"); ok {
		details.PositionTicks = ticks
		details.HasPositionTicks = true
	}
	if ticks, ok := int64Value(values, "RunTimeTicks"); ok && ticks > 0 {
		details.RunTimeTicks = ticks
		details.HasRunTimeTicks = true
	}
	if played, ok := boolValue(values, "Played"); ok {
		details.Played = &played
	}
	if percentage, ok := float64Value(values, "PlayedPercentage"); ok {
		details.PlayedPercentage = &percentage
	}
	return details
}

// normalizePlayMethod maps a client-reported PlayMethod to a bounded value.
func normalizePlayMethod(method string) string {
	switch strings.ToLower(strings.TrimSpace(method)) {
	case "directplay":
		return "DirectPlay"
	case "directstream":
		return "DirectStream"
	case "transcode":
		return "Transcode"
	default:
		return ""
	}
}

func firstValue(values url.Values, names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(values.Get(name)); value != "" {
			return value
		}
	}
	return ""
}

func int64Value(values url.Values, names ...string) (int64, bool) {
	for _, name := range names {
		if raw := strings.TrimSpace(values.Get(name)); raw != "" {
			v, err := strconv.ParseInt(raw, 10, 64)
			return v, err == nil
		}
	}
	return 0, false
}

func float64Value(values url.Values, names ...string) (float64, bool) {
	for _, name := range names {
		if raw := strings.TrimSpace(values.Get(name)); raw != "" {
			v, err := strconv.ParseFloat(raw, 64)
			return v, err == nil
		}
	}
	return 0, false
}

func boolValue(values url.Values, names ...string) (bool, bool) {
	for _, name := range names {
		if raw := strings.TrimSpace(values.Get(name)); raw != "" {
			v, err := strconv.ParseBool(raw)
			return v, err == nil
		}
	}
	return false, false
}

type resumePolicy struct {
	MinPct             float64
	MaxPct             float64
	MinDurationSeconds float64
}

func (s *Server) resumePolicyForState(state *domain.PlaybackState) resumePolicy {
	policy := resumePolicy{MinPct: s.cfg.MinResumePct, MaxPct: s.cfg.MaxResumePct, MinDurationSeconds: s.cfg.MinResumeDurationSeconds}
	if state != nil && (strings.EqualFold(state.ItemType, "AudioBook") || strings.EqualFold(state.ItemType, "Book")) {
		policy.MinDurationSeconds = 0
	}
	return policy
}

func recomputePlayedPercentage(state *domain.PlaybackState) {
	state.PlayedPercentage = nil
	if percentage, ok := playedPercentageForItem(state, nil); ok {
		state.PlayedPercentage = &percentage
	}
}

func applyStoppedPlaybackState(state *domain.PlaybackState, now time.Time, policy resumePolicy) {
	state.PlaybackPositionTicks = max(0, state.PlaybackPositionTicks)
	recomputePlayedPercentage(state)
	if state.PlayedPercentage == nil {
		return
	}
	percentage := *state.PlayedPercentage
	durationSeconds := float64(state.RunTimeTicks) / float64(embyTicksPerSecond)
	switch {
	case percentage < policy.MinPct:
		state.PlaybackPositionTicks = 0
		state.PlayedPercentage = nil
	case percentage > policy.MaxPct || state.PlaybackPositionTicks >= state.RunTimeTicks-embyTicksPerSecond ||
		(policy.MinDurationSeconds > 0 && durationSeconds < policy.MinDurationSeconds):
		if !state.Played {
			state.PlayCount++
		}
		state.Played = true
		state.PlaybackPositionTicks = 0
		state.PlayedPercentage = floatPtr(100)
		state.LastPlayedDate = &now
	}
}
