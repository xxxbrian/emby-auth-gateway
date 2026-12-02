package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
)

const concurrentPlaybackResponse = `{"error":"playback_access_denied","message":"Playback denied because the concurrent playback limit was exceeded.","reason_code":"max_concurrent_sessions_exceeded"}`

func playbackInfoItemID(method, rel string) (string, bool) {
	if method != http.MethodGet && method != http.MethodPost {
		return "", false
	}
	parts := strings.Split(strings.Trim(rel, "/"), "/")
	if len(parts) != 3 || !strings.EqualFold(parts[0], "Items") || strings.TrimSpace(parts[1]) == "" || !strings.EqualFold(parts[2], "PlaybackInfo") {
		return "", false
	}
	return parts[1], true
}

type replayReadErrorReader struct {
	prefix       []byte
	err          error
	errorPending bool
	remainder    io.Reader
}

func (r *replayReadErrorReader) Read(p []byte) (int, error) {
	if len(r.prefix) > 0 {
		n := copy(p, r.prefix)
		r.prefix = r.prefix[n:]
		if len(r.prefix) == 0 && r.errorPending {
			r.errorPending = false
			return n, r.err
		}
		return n, nil
	}
	if r.errorPending {
		r.errorPending = false
		return 0, r.err
	}
	return r.remainder.Read(p)
}

func isConcurrentPlaybackDenial(resp *http.Response) bool {
	const limit = 48 << 10
	owner := wrapResponseBodyOnce(resp)
	if owner == nil {
		return false
	}
	original := owner.reader
	data, err := io.ReadAll(io.LimitReader(original, limit+1))
	restore := func() {
		owner.replaceReader(io.MultiReader(bytes.NewReader(data), original))
	}
	if err != nil {
		owner.replaceReader(&replayReadErrorReader{prefix: data, err: err, errorPending: true, remainder: original})
		return false
	}
	if len(data) > limit {
		restore()
		return false
	}
	if !hasConcurrentPlaybackReason(data) {
		restore()
		return false
	}
	return true
}

func hasConcurrentPlaybackReason(data []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return false
	}
	count := 0
	var reason string
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return false
		}
		name, ok := key.(string)
		if !ok {
			return false
		}
		var value any
		if err := decoder.Decode(&value); err != nil {
			return false
		}
		if strings.EqualFold(name, "reason_code") {
			count++
			if count > 1 {
				return false
			}
			reason, ok = value.(string)
			if !ok {
				return false
			}
		}
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim('}') {
		return false
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return false
	}
	return count == 1 && reason == "max_concurrent_sessions_exceeded"
}

func (s *Server) writeConcurrentPlaybackDenied(w http.ResponseWriter, r *http.Request, rel string, session *Session, key playbackGuardKey) {
	if s.playbackGuards.deny(key) {
		s.audit(r.Context(), AuditLog{GatewayUserID: session.GatewayUserID, SyntheticUserID: session.SyntheticUserID, Event: "playback_concurrency_denied", Message: "playback denied because the concurrent playback limit was exceeded", RemoteIP: s.clientIP(r), Method: r.Method, Path: rel, Status: http.StatusForbidden})
	}
	s.emit(observe.Event{
		Kind:       observe.KindCapacityReject,
		Outcome:    observe.OutcomeDenied,
		RouteClass: observe.RoutePlayback,
		UserID:     sessionGatewayUserID(session),
		Username:   sessionUsername(session),
		SessionID:  sessionTokenHash(session),
		Device:     sessionDevice(session),
		ItemID:     key.ItemID,
	})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusForbidden)
	_, _ = io.WriteString(w, concurrentPlaybackResponse)
}
