package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/subtitles"
	"github.com/xxxbrian/emby-auth-gateway/internal/transcode"
)

// This predicate is deliberately narrower than browser detection. Neither a
// DeviceProfile nor a VTT request opts a native session into subtitle work.
func (s *Server) isSubtitleWebRequest(r *http.Request, session *Session) bool {
	if s.cfg.Subtitles == nil && !s.cfg.WebSubtitlesEnabled || s.cfg.WebContext == nil || session == nil || r == nil || !strings.EqualFold(session.Client, "Emby Web") || !s.cfg.WebContext.Valid(r) {
		return false
	}
	client := ExtractClientIdentity(r)
	if client.Client != "" && !strings.EqualFold(client.Client, session.Client) || client.DeviceID != "" && client.DeviceID != session.DeviceID {
		return false
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) || u.User != nil {
			return false
		}
	}
	return true
}

func subtitlePlaybackID(value any) string {
	root, _ := value.(map[string]any)
	id, _ := root["PlaySessionId"].(string)
	return id
}

func subtitleSourceKey(upstream upstreamRequestSnapshot, itemID string, media transcode.MediaSource) string {
	facts := make([]any, 0, len(media.MediaStreams))
	for _, stream := range media.MediaStreams {
		// Delivery URLs carry rotating credentials; delivery choices change
		// during negotiation. Neither identifies the original media bytes.
		if !stream.IsExternal && (stream.Type == "Video" || stream.Type == "Audio") {
			facts = append(facts, []any{stream.Index, stream.Type, stream.Codec, stream.Profile, stream.BitDepth, stream.Width, stream.Height, stream.Channels})
		}
	}
	data, _ := json.Marshal([]any{upstream.baseURL, upstream.serverID, upstream.userID, itemID, media.ID, media.Size, media.RunTimeTicks, media.Container, facts})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// webSubtitleMediaSource reads the MediaSource and Stream fields this package
// consumes straight from the already-decoded JSON object, replacing a
// per-source json.Marshal + Unmarshal. Parity with that round trip is kept on
// the consumed fields only: a null string, header value or stream element reads
// as a zero value, a non-object header map or non-bool IsExternal rejects the
// source, and integer fields still reject strings and fractions. Unconsumed
// fields (Level, BitRate, ChannelLayout, Bitrate, ...) are not validated.
func webSubtitleMediaSource(obj map[string]any) (transcode.MediaSource, bool) {
	var media transcode.MediaSource
	var ok bool
	if media.ID, ok = webSubtitleText(obj, "Id"); !ok || media.ID == "" {
		return transcode.MediaSource{}, false
	}
	for _, f := range []struct {
		name string
		dst  *string
	}{{"Name", &media.Name}, {"Container", &media.Container}, {"DirectStreamUrl", &media.DirectStreamURL}} {
		if *f.dst, ok = webSubtitleText(obj, f.name); !ok {
			return transcode.MediaSource{}, false
		}
	}
	for _, f := range []struct {
		name string
		dst  *int64
	}{{"Size", &media.Size}, {"RunTimeTicks", &media.RunTimeTicks}} {
		if *f.dst, _, ok = webSubtitleInt(obj, f.name); !ok {
			return transcode.MediaSource{}, false
		}
	}
	// A populated pointer is distinct from an explicit null, as *int was.
	if index, present, valid := webSubtitleInt(obj, "DefaultSubtitleStreamIndex"); !valid {
		return transcode.MediaSource{}, false
	} else if present {
		converted := int(index)
		media.DefaultSubtitleStreamIndex = &converted
	}
	if raw, present := webSubtitleField(obj, "RequiredHttpHeaders"); present && raw != nil {
		headers, isMap := raw.(map[string]any)
		if !isMap {
			return transcode.MediaSource{}, false
		}
		media.RequiredHTTPHeaders = make(map[string]string, len(headers))
		for key, value := range headers {
			text, isText := value.(string)
			if !isText && value != nil {
				return transcode.MediaSource{}, false
			}
			media.RequiredHTTPHeaders[key] = text
		}
	}
	// A present list reads as an empty non-nil slice; a null element reads as
	// the zero-value stream, both as the round trip did.
	if raw, present := webSubtitleField(obj, "MediaStreams"); present && raw != nil {
		streams, isList := raw.([]any)
		if !isList {
			return transcode.MediaSource{}, false
		}
		media.MediaStreams = make([]transcode.Stream, 0, len(streams))
		for _, entry := range streams {
			var stream transcode.Stream
			if fields, isMap := entry.(map[string]any); entry != nil && (!isMap || !webSubtitleStream(fields, &stream)) {
				return transcode.MediaSource{}, false
			}
			media.MediaStreams = append(media.MediaStreams, stream)
		}
	}
	return media, true
}

// webSubtitleField resolves a MediaSource key for subtitle decoding, preferring
// an exact match and otherwise the lexicographically smallest case-insensitive
// one, so a payload carrying conflicting spellings decodes deterministically
// rather than by map iteration order. It is local to the subtitle decoder; the
// shared field() keeps its own contract for the other JSON helpers.
func webSubtitleField(obj map[string]any, name string) (any, bool) {
	if value, ok := obj[name]; ok {
		return value, true
	}
	match, found := "", false
	for key := range obj {
		if strings.EqualFold(key, name) && (!found || key < match) {
			match, found = key, true
		}
	}
	if !found {
		return nil, false
	}
	return obj[match], true
}

// webSubtitleText reads a string field: absent and null are empty, a non-string
// is a decode error.
func webSubtitleText(obj map[string]any, name string) (string, bool) {
	value, ok := webSubtitleField(obj, name)
	if !ok || value == nil {
		return "", true
	}
	text, ok := value.(string)
	return text, ok
}

func isBool(value any) bool { _, ok := value.(bool); return ok }

// webSubtitleInt reads an integer field. present reports a non-null value so a
// *int target keeps nil for an explicit null; a string or fraction is an error.
func webSubtitleInt(obj map[string]any, name string) (value int64, present, ok bool) {
	raw, found := webSubtitleField(obj, name)
	if !found || raw == nil {
		return 0, false, true
	}
	if number, isNumber := raw.(json.Number); isNumber {
		parsed, err := number.Int64()
		return parsed, true, err == nil
	}
	float, isFloat := raw.(float64)
	if !isFloat || float != math.Trunc(float) || float < -1<<53 || float > 1<<53 {
		return 0, true, false
	}
	return int64(float), true, true
}

// webSubtitleStream fills the stream fields the source key and the track builder
// read. A bad string, integer or bool field rejects the whole source, as the
// previous whole-MediaSource unmarshal failure did.
func webSubtitleStream(obj map[string]any, stream *transcode.Stream) bool {
	var ok bool
	for _, f := range []struct {
		name string
		dst  *string
	}{{"Type", &stream.Type}, {"Codec", &stream.Codec}, {"Profile", &stream.Profile},
		{"DeliveryUrl", &stream.DeliveryURL}, {"DeliveryMethod", &stream.DeliveryMethod}} {
		if *f.dst, ok = webSubtitleText(obj, f.name); !ok {
			return false
		}
	}
	var index, bitDepth, width, height, channels, rate int64
	for _, f := range []struct {
		name string
		dst  *int64
	}{{"Index", &index}, {"BitDepth", &bitDepth}, {"Width", &width},
		{"Height", &height}, {"Channels", &channels}, {"SampleRate", &rate}} {
		if *f.dst, _, ok = webSubtitleInt(obj, f.name); !ok {
			return false
		}
	}
	stream.Index, stream.BitDepth, stream.Width = int(index), int(bitDepth), int(width)
	stream.Height, stream.Channels, stream.SampleRate = int(height), int(channels), int(rate)
	// IsExternal reaches subtitleSourceKey, so a non-bool must reject the source;
	// an absent or null value reads false, as the round trip did.
	switch value, found := webSubtitleField(obj, "IsExternal"); {
	case value == nil:
		return true
	case found && !isBool(value):
		return false
	default:
		stream.IsExternal = value.(bool)
		return true
	}
}

// Only deliberate detail/PlaybackInfo requests can probe upstream subtitle
// delivery. Listing a library merely projects already-ready results.
func subtitleDetailRequest(method string, route proxyRoute) bool {
	if route.kind == routePlaybackInfo {
		return true
	}
	if method != http.MethodGet {
		return false
	}
	parts := route.segments
	return len(parts) == 2 && strings.EqualFold(parts[0], "Items") || len(parts) == 4 && strings.EqualFold(parts[0], "Users") && strings.EqualFold(parts[2], "Items")
}

func (s *Server) filterWebSubtitles(ctx context.Context, ex *proxyExchange, value any, playbackResponse bool) {
	// One small deadline bounds all sources in the response, including probes.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	r, rw := ex.r, ex.responseRewriter()
	options := ex.playbackOptions
	var itemID string
	isInfo := ex.isPlaybackInfo()
	playID := subtitlePlaybackID(value)
	probe := subtitleDetailRequest(r.Method, ex.route)
	if isInfo {
		itemID = ex.route.itemID
		probe = probe && options != nil
	} else {
		index, err := playbackStreamIndex(playbackParameters{query: r.URL.Query()}, "SubtitleStreamIndex", -1)
		probe = probe && err == nil
		options = &playbackOptions{request: transcode.Request{SubtitleStreamIndex: index}}
	}
	var walk func(any, string, int)
	walk = func(value any, inherited string, depth int) {
		if depth > 64 {
			return
		}
		switch obj := value.(type) {
		case []any:
			for _, child := range obj {
				walk(child, inherited, depth+1)
			}
		case map[string]any:
			id := inherited
			if own, _ := obj["Id"].(string); own != "" && isBaseItemJSON(obj) {
				id = own
			}
			if sources, ok := obj["MediaSources"].([]any); ok {
				var firstStreams []any
				hasSubtitles := false
				for i, raw := range sources {
					media, ok := raw.(map[string]any)
					if !ok {
						continue
					}
					ready := s.prepareWebSubtitleSource(ctx, rw, media, id, playID, probe && i < 4, playbackResponse && isInfo, options)
					if i == 0 {
						firstStreams, _ = media["MediaStreams"].([]any)
					}
					hasSubtitles = hasSubtitles || ready
				}
				if _, exists := obj["MediaStreams"]; exists && firstStreams != nil {
					obj["MediaStreams"] = firstStreams
				}
				obj["HasSubtitles"] = hasSubtitles
			} else if streams, ok := obj["MediaStreams"].([]any); ok {
				// Metadata without a source binding cannot advertise a local URL.
				obj["MediaStreams"] = filterSubtitleStreams(streams, nil)
				obj["HasSubtitles"], obj["DefaultSubtitleStreamIndex"] = false, -1
			}
			for key, child := range obj {
				if key == "MediaSources" || key == "MediaStreams" || key == "UserData" {
					continue
				}
				walk(child, id, depth+1)
			}
		}
	}
	walk(value, itemID, 0)
}

func (s *Server) prepareWebSubtitleSource(ctx context.Context, rw proxyRewriter, obj map[string]any, itemID, playID string, probe, info bool, options *playbackOptions) bool {
	streams, ok := obj["MediaStreams"].([]any)
	if !ok {
		return false
	}
	media, ok := webSubtitleMediaSource(obj)
	if !ok || itemID == "" {
		obj["MediaStreams"] = filterSubtitleStreams(streams, nil)
		obj["HasSubtitles"], obj["DefaultSubtitleStreamIndex"] = false, -1
		return false
	}
	input := s.webSubtitleInput(rw, obj, media, itemID, playID)
	selection := subtitles.Selection{Probe: probe, Index: media.DefaultSubtitleStreamIndex, Recover: probe}
	if options != nil {
		if options.request.SubtitleStreamIndex != nil {
			selection.Index = options.request.SubtitleStreamIndex
		}
		if options.sourceID == "" || options.sourceID == media.ID {
			selection.Playback = info && options.playback
		} else {
			selection.Recover = false
		}
	}
	var ready []subtitles.Ready
	if s.cfg.Subtitles != nil {
		ready = s.cfg.Subtitles.Prepare(ctx, input, selection)
	}
	available := make(map[int]map[string]any, len(ready))
	for _, entry := range ready {
		for _, raw := range streams {
			stream, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			index, _ := int64Field(stream, "Index")
			if stream["Type"] != "Subtitle" || int(index) != entry.Index {
				continue
			}
			urlValue := "/Videos/" + url.PathEscape(itemID) + "/gateway-subtitles/" + entry.ID + "/stream." + entry.Format
			if rw.clientToken != "" {
				urlValue += "?api_key=" + url.QueryEscape(rw.clientToken)
			}
			stream["DeliveryUrl"], stream["DeliveryMethod"] = urlValue, "External"
			stream["IsExternalUrl"], stream["IsChunkedResponse"], stream["IsTextSubtitleStream"] = false, false, true
			available[entry.Index] = stream
			break
		}
	}
	obj["MediaStreams"] = filterSubtitleStreams(streams, available)
	obj["HasSubtitles"] = len(available) != 0
	chosen := -1
	if selection.Index != nil {
		if _, ok := available[*selection.Index]; ok {
			chosen = *selection.Index
		}
	}
	obj["DefaultSubtitleStreamIndex"] = chosen
	return len(available) > 0
}

func filterSubtitleStreams(streams []any, ready map[int]map[string]any) []any {
	out := make([]any, 0, len(streams))
	for _, raw := range streams {
		stream, ok := raw.(map[string]any)
		if !ok || stream["Type"] != "Subtitle" {
			out = append(out, raw)
			continue
		}
		index, _ := int64Field(stream, "Index")
		if visible := ready[int(index)]; visible != nil {
			out = append(out, visible)
		}
	}
	return out
}

func (s *Server) webSubtitleInput(rw proxyRewriter, obj map[string]any, media transcode.MediaSource, itemID, playID string) subtitles.Input {
	session, upstream := rw.session, rw.upstream
	access := s.newAudioSourceAccess(rw, itemID, media)
	if playID == "" {
		playID = "preview:" + itemID + ":" + media.ID
	}
	input := subtitles.Input{Owner: session.GatewayTokenHash, PlaybackID: playID, ItemID: itemID, SourceID: media.ID,
		SourceKey: subtitleSourceKey(upstream, itemID, media), SourceName: media.Name,
		Size: media.Size, Container: media.Container}
	// Cached caption delivery must retain the original upstream binding even
	// when it needs no source read. Loading runtime state does not authenticate
	// upstream or perform an origin request, unlike upstreamAuth.Ensure.
	input.Valid = func(ctx context.Context) bool {
		if !access.valid(ctx) {
			return false
		}
		runtime, err := s.store.LoadDefaultUpstreamRuntime(ctx)
		if err != nil {
			return false
		}
		current, err := upstreamRequestSnapshotFromRuntimeEndpoint(runtime, upstream.endpointKey)
		return err == nil && sameSubtitleBinding(current, upstream)
	}
	var versionMu sync.Mutex
	var expectedETag string
	input.Open = func(ctx context.Context, offset, length int64) (io.ReadCloser, error) {
		body, _, err := access.open(ctx, offset, length)
		if err != nil {
			return nil, err
		}
		versionMu.Lock()
		expected := expectedETag
		versionMu.Unlock()
		current, _ := body.(*audioSourceBody)
		if expected != "" && (current == nil || current.etag != expected) {
			_ = body.Close()
			return nil, transcode.ErrSource
		}
		return body, nil
	}
	paths := make(map[int]string)
	for _, raw := range obj["MediaStreams"].([]any) {
		stream, ok := raw.(map[string]any)
		if !ok || stream["Type"] != "Subtitle" {
			continue
		}
		index, ok := int64Field(stream, "Index")
		if !ok || index < 0 || index > 1024 || len(input.Tracks) >= 64 {
			continue
		}
		codec, _ := stream["Codec"].(string)
		language, _ := stream["Language"].(string)
		name, _ := stream["DisplayTitle"].(string)
		external, _ := stream["IsExternal"].(bool)
		input.Tracks = append(input.Tracks, subtitles.Track{Index: int(index), Codec: codec, Language: language, Name: name, External: external})
		paths[int(index)], _ = stream["DeliveryUrl"].(string)
	}
	input.ValidTrack = func(ctx context.Context, track subtitles.Track) bool {
		delivery, ok := rw.webSubtitleDeliveryURL(itemID, paths[track.Index])
		if !ok {
			return false
		}
		path := delivery.Path
		decision, err := s.store.CheckPathPolicy(ctx, http.MethodGet, path)
		if err != nil || !decision.Allowed {
			return false
		}
		runtime, err := s.store.LoadDefaultUpstreamRuntime(ctx)
		if err != nil {
			return false
		}
		current, err := s.selectUpstreamSnapshot(ctx, runtime, http.MethodGet, path, false)
		return err == nil && sameSubtitleBinding(current, upstream)
	}
	input.Validate = func(ctx context.Context) (string, bool, error) {
		if media.Size <= 0 {
			return "", false, subtitles.ErrUnavailable
		}
		body, _, err := access.open(ctx, 0, min(4096, media.Size))
		if err != nil {
			return "", false, err
		}
		data, err := io.ReadAll(body)
		_ = body.Close()
		if err != nil {
			return "", false, err
		}
		etag := ""
		if current, ok := body.(*audioSourceBody); ok {
			etag = current.etag
		}
		strong := strings.HasPrefix(etag, "\"") && strings.HasSuffix(etag, "\"")
		if strong {
			versionMu.Lock()
			expectedETag = etag
			versionMu.Unlock()
			return etag, true, nil
		}
		versionMu.Lock()
		expectedETag = ""
		versionMu.Unlock()
		hash := sha256.Sum256(data)
		return hex.EncodeToString(hash[:]), false, nil
	}
	input.Fetch = func(ctx context.Context, track subtitles.Track) ([]byte, string, error) {
		return s.fetchWebSubtitle(ctx, rw, itemID, paths[track.Index])
	}
	return input
}

func sameSubtitleBinding(current, captured upstreamRequestSnapshot) bool {
	return current.serverID == captured.serverID && current.userID == captured.userID && current.baseURL == captured.baseURL
}

func (rw proxyRewriter) webSubtitleDeliveryURL(itemID, raw string) (*url.URL, bool) {
	if raw == "" {
		return nil, false
	}
	ref := rw.rewriteMediaReference(raw, false)
	u, err := url.Parse(ref)
	if err != nil || u.IsAbs() || u.Host != "" || !strings.HasPrefix(strings.ToLower(u.Path), "/videos/"+strings.ToLower(itemID)+"/") || !strings.Contains(strings.ToLower(u.Path), "/subtitles/") {
		return nil, false
	}
	return u, true
}

// Fetch only an owned delivery path using the existing routing/auth/policy
// stack. Unrecognized external URLs never create a new generic fetch proxy.
func (s *Server) fetchWebSubtitle(ctx context.Context, rw proxyRewriter, itemID, raw string) ([]byte, string, error) {
	captured, token := rw.upstream, rw.clientToken
	u, ok := rw.webSubtitleDeliveryURL(itemID, raw)
	if !ok {
		return nil, "", subtitles.ErrUnavailable
	}
	decision, err := s.store.CheckPathPolicy(ctx, http.MethodGet, u.Path)
	if err != nil || !decision.Allowed {
		return nil, "", subtitles.ErrUnavailable
	}
	runtime, err := s.upstreamAuth.Ensure(ctx)
	if err != nil {
		return nil, "", err
	}
	upstream, err := s.selectUpstreamSnapshot(ctx, runtime, http.MethodGet, u.Path, false)
	if err != nil || upstream.serverID != captured.serverID || upstream.userID != captured.userID {
		return nil, "", subtitles.ErrUnavailable
	}
	targetRW := rw
	targetRW.upstream = upstream
	target, err := targetRW.proxyURL(u.EscapedPath(), u.RawQuery)
	if err != nil {
		return nil, "", err
	}
	req, err := s.newUpstreamRequest(withRedirectCredentialTokens(ctx, token, upstream.token), http.MethodGet, target, nil, nil, nil, upstream)
	if err != nil {
		return nil, "", err
	}
	resp, err := s.doUpstream(nil, req)
	if err != nil {
		return nil, "", subtitles.ErrUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", subtitles.ErrUnavailable
	}
	data, err := readLimited(resp.Body, 8<<20)
	if s.meter != nil {
		s.meter.AddIngress(int64(len(data)))
	}
	if err != nil {
		return nil, "", subtitles.ErrUnavailable
	}
	format := "vtt"
	switch {
	case strings.HasSuffix(strings.ToLower(u.Path), ".ass"), strings.HasSuffix(strings.ToLower(u.Path), ".ssa"):
		format = "ass"
	case strings.HasSuffix(strings.ToLower(u.Path), ".srt"):
		format = "srt"
	}
	return data, format, nil
}

func (s *Server) handleWebSubtitleRoute(ex *proxyExchange) bool {
	if s.cfg.Subtitles == nil && !s.cfg.WebSubtitlesEnabled {
		return false
	}
	w, r, session := ex.w, ex.r, ex.session
	if s.cfg.Subtitles == nil || !s.isSubtitleWebRequest(r, session) {
		http.NotFound(w, r)
		return true
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return true
	}
	reader, format, err := s.cfg.Subtitles.Open(r.Context(), session.GatewayTokenHash, ex.route.itemID, ex.route.segments[3])
	if err != nil {
		if errors.Is(err, context.Canceled) || r.Context().Err() != nil {
			panic(http.ErrAbortHandler)
		}
		http.NotFound(w, r)
		return true
	}
	defer reader.Close()
	file := ex.route.segments[4]
	if file != "stream."+format {
		http.NotFound(w, r)
		return true
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	if format == "ass" {
		w.Header().Set("Content-Type", "text/x-ssa; charset=utf-8")
	}
	http.ServeContent(newCountedWriter(w, s.meter, nil), r, file, time.Time{}, reader)
	return true
}

func (s *Server) noteWebSubtitlePlayback(ex *proxyExchange, playID string) {
	if s.cfg.Subtitles == nil || playID == "" || !s.isSubtitleWebRequest(ex.r, ex.session) {
		return
	}
	if ex.route.playbackEvent == "stopped" {
		s.cfg.Subtitles.End(ex.session.GatewayTokenHash, playID)
	} else {
		s.cfg.Subtitles.Touch(ex.session.GatewayTokenHash, playID)
	}
}
