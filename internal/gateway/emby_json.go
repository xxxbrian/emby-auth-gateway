package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

func decodeEmbyJSON(data []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if len(bytes.Trim(data[decoder.InputOffset():], " \t\r\n")) != 0 {
		return errors.New("trailing JSON data")
	}
	return nil
}

func (s *Server) tryWriteProxyJSON(ex *proxyExchange, resp *http.Response, data []byte, started time.Time) bool {
	w, r, session := ex.w, ex.r, ex.session
	var value any
	if err := decodeEmbyJSON(data, &value); err != nil {
		return false
	}
	oldPlayID := ""
	if s.isSubtitleWebRequest(r, session) {
		if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
			oldPlayID = subtitlePlaybackID(value)
			s.filterWebSubtitles(r.Context(), ex, value, true)
		}
		// Error responses skip filtering without reopening the fallback pass:
		// they carry no playable media, and probing their subtitle delivery
		// upstream would rewrite the error body for nothing.
		ex.subtitlesFiltered = true
	}
	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		if err := s.negotiateAudioResponse(ex, value); err != nil {
			writeAudioError(w, err)
			return true
		}
	}
	if next := subtitlePlaybackID(value); s.cfg.Subtitles != nil && oldPlayID != "" && next != "" && next != oldPlayID {
		s.cfg.Subtitles.MovePlayback(session.GatewayTokenHash, oldPlayID, next)
		if options := ex.playbackOptions; options != nil && options.previousID != "" && options.previousID != next {
			s.cfg.Subtitles.MovePlayback(session.GatewayTokenHash, options.previousID, next)
		}
	}
	if s.meter != nil && len(data) > 0 {
		s.meter.AddIngress(int64(len(data)))
	}
	rewritten := s.rewriteProxyJSON(r.Context(), ex, value)
	payload, err := json.Marshal(rewritten)
	if err != nil {
		s.handlePreHeaderProxyFailure(ex, err, proxyFailureDetails{Event: "proxy_rewrite_failed", AuditMessage: "proxy json encode failed", ClientBody: "response encode failed", FallbackKind: "upstream_read_error", Duration: time.Since(started), UpstreamStatus: resp.StatusCode})
		return true
	}
	payload = append(payload, '\n')
	s.writeRewrittenRepresentation(ex, resp, payload, func() {
		commitProxyResponseHeaders(ex, resp, proxyResponseJSON)
		w.Header().Set("Content-Type", "application/json")
	})
	return true
}
