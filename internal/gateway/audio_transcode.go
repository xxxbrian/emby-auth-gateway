package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
	"github.com/xxxbrian/emby-auth-gateway/internal/transcode"
)

func (s *Server) negotiateAudioResponse(ex *proxyExchange, value any) error {
	r, session, upstream, gatewayToken := ex.r, ex.session, ex.upstream, ex.responseToken()
	if s.cfg.Transcoder == nil || session == nil {
		return nil
	}
	options := ex.playbackOptions
	if options == nil {
		return nil
	}
	root, ok := value.(map[string]any)
	if !ok || root["ErrorCode"] != nil {
		return nil
	}
	sources, ok := root["MediaSources"].([]any)
	if !ok || len(sources) == 0 {
		return nil
	}
	retirePrevious := func() {
		if options.playback && strings.HasPrefix(options.previousID, "eag-") {
			s.cfg.Transcoder.RetireOnStop(session.GatewayTokenHash, options.previousID, ex.route.itemID)
		}
	}
	if len(options.request.Profile.DirectPlayProfiles)+len(options.request.Profile.TranscodingProfiles) == 0 {
		retirePrevious()
		return nil
	}
	var selected map[string]any
	for _, raw := range sources {
		source, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		id, _ := source["Id"].(string)
		if options.sourceID == "" || id == options.sourceID {
			selected = source
			break
		}
	}
	if selected == nil {
		return nil
	}
	data, err := json.Marshal(selected)
	if err != nil {
		return nil
	}
	var media transcode.MediaSource
	if err := json.Unmarshal(data, &media); err != nil || media.ID == "" || len(media.MediaStreams) == 0 {
		return nil
	}
	request := options.request
	if ex.subtitlesFiltered {
		request.SubtitleStreamIndex = media.DefaultSubtitleStreamIndex
	}
	plan, err := transcode.Choose(media, request)
	if err != nil || plan == nil {
		retirePrevious()
		return nil
	}
	// A metadata preview advertises capability without registering an execution
	// plan; the subsequent IsPlayback request obtains its authenticated URL.
	if !options.playback {
		selected["SupportsTranscoding"] = true
		return nil
	}
	itemID := ex.route.itemID
	source := s.audioSource(ex, itemID, media)
	identity := transcode.Identity{Owner: session.GatewayTokenHash, UserID: session.GatewayUserID, Username: session.GatewayUsername, Device: session.Device, ItemID: itemID}
	identity.SourceRef = MediaSourceRef(upstream.serverID, upstream.userID)
	nameCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	if value, status, _, err := s.fetchBackendJSON(nameCtx, ex, userItemsPath(session.SyntheticUserID)+"/"+url.PathEscape(itemID), ""); err == nil && status == http.StatusOK {
		if item, ok := value.(map[string]any); ok {
			identity.ItemName, _ = item["Name"].(string)
		}
	}
	cancel()
	id, err := s.cfg.Transcoder.Create(identity, source, *plan, options.start)
	if err != nil {
		if errors.Is(err, transcode.ErrCapacity) {
			retirePrevious()
			return nil
		}
		return err
	}
	if options.previousID != "" {
		s.cfg.Transcoder.LinkReplacement(session.GatewayTokenHash, options.previousID, id)
	}
	mediaURL := "/Videos/" + url.PathEscape(itemID) + "/audio/" + id + "/index.m3u8"
	if gatewayToken != "" {
		mediaURL += "?api_key=" + url.QueryEscape(gatewayToken)
	}
	selected["SupportsDirectPlay"], selected["SupportsDirectStream"], selected["SupportsTranscoding"] = false, false, true
	selected["TranscodingUrl"], selected["TranscodingSubProtocol"], selected["TranscodingContainer"] = mediaURL, "hls", plan.Container
	root["PlaySessionId"], root["MediaSources"] = id, []any{selected}
	return nil
}

func (s *Server) handleAudioStop(ex *proxyExchange) bool {
	if s.cfg.Transcoder == nil {
		return false
	}
	// Clients spell PlaySessionId in different cases, like every other playback
	// parameter. The canonical spelling wins whenever it is present, even with
	// an empty value; competing aliases resolve in sorted key order so one
	// request can never change dispatch from one try to the next.
	query := ex.r.URL.Query()
	id := ""
	if values, ok := query["PlaySessionId"]; ok {
		if len(values) > 0 {
			id = values[0]
		}
	} else {
		var aliases []string
		for key := range query {
			if strings.EqualFold(key, "PlaySessionId") {
				aliases = append(aliases, key)
			}
		}
		slices.Sort(aliases)
		for _, key := range aliases {
			if len(query[key]) > 0 {
				id = query[key][0]
				break
			}
		}
	}
	if !strings.HasPrefix(id, "eag-") {
		return false
	}
	s.cfg.Transcoder.StopEncoding(ex.session.GatewayTokenHash, id)
	ex.w.WriteHeader(http.StatusNoContent)
	return true
}

func (s *Server) handleAudioStream(ex *proxyExchange) bool {
	m := s.cfg.Transcoder
	if m == nil {
		return false
	}
	w, r, session, token := ex.w, ex.r, ex.session, ex.clientToken
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return true
	}
	w.Header().Set("Cache-Control", "private, no-store")
	parts := ex.route.segments
	id, file := parts[3], parts[4]
	if !m.OwnsItem(session.GatewayTokenHash, id, parts[1]) {
		http.NotFound(w, r)
		return true
	}
	if file == "index.m3u8" {
		playlist, err := m.Manifest(r.Context(), session.GatewayTokenHash, id)
		if err != nil {
			writeAudioError(w, err)
			return true
		}
		if token != "" {
			q := "?api_key=" + url.QueryEscape(token)
			lines := strings.Split(playlist, "\n")
			for i, line := range lines {
				if strings.HasPrefix(line, "#EXT-X-MAP:") {
					lines[i] = strings.Replace(line, "init.mp4\"", "init.mp4"+q+"\"", 1)
				} else if line != "" && !strings.HasPrefix(line, "#") {
					lines[i] += q
				}
			}
			playlist = strings.Join(lines, "\n")
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Content-Length", strconv.Itoa(len(playlist)))
		if r.Method == http.MethodGet {
			_, _ = countEgressWrite(w, s.meter, nil, []byte(playlist))
		}
		return true
	}
	index := -1
	container := m.Container(session.GatewayTokenHash, id)
	extension := ".m4s"
	if container == "ts" {
		extension = ".ts"
	}
	if file == "init.mp4" && container != "mp4" {
		http.NotFound(w, r)
		return true
	}
	if file != "init.mp4" {
		if !strings.HasSuffix(file, extension) {
			http.NotFound(w, r)
			return true
		}
		var err error
		index, err = strconv.Atoi(strings.TrimSuffix(file, extension))
		if err != nil || index < 0 {
			http.NotFound(w, r)
			return true
		}
	}
	generation := s.mediaGate.generation.Load()
	reader, _, err := m.Open(r.Context(), session.GatewayTokenHash, id, index)
	if err != nil {
		writeAudioError(w, err)
		return true
	}
	s.clearMediaWriteDeadlineNow(ex, &http.Response{StatusCode: http.StatusOK})
	ctx, release := s.mediaGate.begin(r.Context(), generation)
	if release == nil {
		_ = reader.Close()
		panic(http.ErrAbortHandler)
	}
	defer release()
	defer reader.Close()
	defer interruptMediaIO(ctx, w, nil)()
	w.Header().Set("Content-Type", "video/mp4")
	if container == "ts" {
		w.Header().Set("Content-Type", "video/mp2t")
	}
	var transfer *telemetry.TransferHandle
	if s.meter != nil {
		transfer = s.meter.BeginTransfer(telemetry.TransferMeta{
			SourceRef: m.SourceRef(session.GatewayTokenHash, id),
			SessionID: session.GatewayTokenHash, UserID: session.GatewayUserID, Username: session.GatewayUsername,
			Device: session.Device, ItemID: parts[1], MediaMode: observe.MediaHLS, Method: r.Method,
		})
		// ServeContent reports no error; a client leaving is not a failure.
		defer func() { transfer.End(nil) }()
	}
	http.ServeContent(newCountedWriter(w, s.meter, transfer), r.WithContext(ctx), file, time.Time{}, reader)
	if ctx.Err() != nil {
		panic(http.ErrAbortHandler)
	}
	return true
}

func writeAudioError(w http.ResponseWriter, err error) {
	status, code := http.StatusBadGateway, "audio_conversion_failed"
	switch {
	case errors.Is(err, transcode.ErrNotFound):
		status, code = http.StatusNotFound, "playback_unavailable"
	case errors.Is(err, transcode.ErrCapacity):
		status, code = http.StatusServiceUnavailable, "conversion_capacity_exhausted"
	case errors.Is(err, transcode.ErrIndex), errors.Is(err, transcode.ErrUnsupported):
		status, code = http.StatusUnprocessableEntity, "media_not_supported"
	case errors.Is(err, context.Canceled):
		panic(http.ErrAbortHandler)
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, status, map[string]string{"error": code, "message": code})
}

func (s *Server) noteAudioPlayback(ex *proxyExchange, details playbackDetails) (string, bool, bool) {
	session := ex.session
	playID := details.PlaySessionID
	if s.cfg.Transcoder == nil {
		return "", false, false
	}
	if details.ItemID != "" && ex.route.playbackEvent != "stopped" {
		directPlayStart := ex.route.playbackEvent == "playing" && (details.PlayMethod == "DirectPlay" || details.PlayMethod == "DirectStream")
		s.cfg.Transcoder.RetireSuperseded(session.GatewayTokenHash, details.ItemID, playID, directPlayStart)
	}
	if !strings.HasPrefix(playID, "eag-") {
		// A supplied upstream identifier explicitly ends any conversion
		// association; only its presence is reported, never the value.
		return "", false, playID != ""
	}
	if !s.cfg.Transcoder.OwnsItem(session.GatewayTokenHash, playID, details.ItemID) {
		return "", false, false
	}
	var position *int64
	if details.HasPositionTicks {
		ticks := max(0, details.PositionTicks)
		position = &ticks
	}
	s.cfg.Transcoder.NotePlayback(session.GatewayTokenHash, playID, position, details.IsPaused)
	if ex.route.playbackEvent == "stopped" {
		s.cfg.Transcoder.End(session.GatewayTokenHash, playID)
		return playID, false, false
	}
	return playID, details.IsPaused != nil && *details.IsPaused, false
}
