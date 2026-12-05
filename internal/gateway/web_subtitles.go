package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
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

// The six scalar fields use the lower bits. A second spelling of a consumed
// field sets the same bit twice and triggers a sorted replay.
const (
	msDefaultSubtitle uint16 = 1 << (6 + iota)
	msHeaders
	msStreams
)

const streamExternalBit uint16 = 1 << 11

// webSubtitleMediaSource reads the consumed MediaSource and Stream fields from
// the decoded JSON object instead of re-marshalling the source. Parity with the
// round trip holds on consumed fields only: null leaves value fields as they
// were, clears pointers, slices and maps, and a wrong type rejects the source.
// Unconsumed fields such as Level, BitRate and ChannelLayout are skipped.
// Colliding case spellings replay in ascending order to reproduce the round
// trip's merge and per-spelling validation.
func webSubtitleMediaSource(obj map[string]any) (transcode.MediaSource, bool) {
	var media transcode.MediaSource
	if !decodeSubtitleObject(obj, &media, applySubtitleMediaSource) || media.ID == "" {
		return transcode.MediaSource{}, false
	}
	return media, true
}

// decodeSubtitleObject applies one consumed key at a time. A key reached twice
// (colliding case spellings) resets target and replays every key in ascending
// order, which is the order json.Marshal emits and therefore the order the old
// round trip unmarshalled.
func decodeSubtitleObject[T any](obj map[string]any, target *T, apply func(*T, string, any) (uint16, bool)) bool {
	initial := *target
	seen, collision := uint16(0), false
	for key, value := range obj {
		bit, ok := apply(target, key, value)
		if bit != 0 && seen&bit != 0 {
			collision = true
		}
		seen |= bit
		if !ok {
			return false
		}
	}
	if !collision {
		return true
	}
	*target = initial
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		if _, ok := apply(target, key, obj[key]); !ok {
			return false
		}
	}
	return true
}

// applySubtitleMediaSource writes one consumed MediaSource key; bit is zero for
// an unconsumed key.
func applySubtitleMediaSource(media *transcode.MediaSource, key string, value any) (uint16, bool) {
	for index, field := range [6]struct {
		name string
		dst  any
	}{{"Id", &media.ID}, {"Name", &media.Name}, {"Container", &media.Container},
		{"DirectStreamUrl", &media.DirectStreamURL}, {"Size", &media.Size}, {"RunTimeTicks", &media.RunTimeTicks}} {
		if !strings.EqualFold(key, field.name) {
			continue
		}
		bit := uint16(1) << index
		if value == nil {
			return bit, true
		}
		switch dst := field.dst.(type) {
		case *string:
			text, ok := subtitleNullableString(value)
			*dst = text
			return bit, ok
		case *int64:
			number, _, ok := subtitleInt(value)
			*dst = number
			return bit, ok
		}
	}
	switch {
	case strings.EqualFold(key, "DefaultSubtitleStreamIndex"):
		if value == nil {
			media.DefaultSubtitleStreamIndex = nil
			return msDefaultSubtitle, true
		}
		number, _, ok := subtitleInt(value)
		if !ok {
			return msDefaultSubtitle, false
		}
		converted := int(number)
		media.DefaultSubtitleStreamIndex = &converted
		return msDefaultSubtitle, true
	case strings.EqualFold(key, "RequiredHttpHeaders"):
		if value == nil {
			media.RequiredHTTPHeaders = nil
			return msHeaders, true
		}
		headers, isMap := value.(map[string]any)
		if !isMap {
			return msHeaders, false
		}
		if media.RequiredHTTPHeaders == nil {
			media.RequiredHTTPHeaders = make(map[string]string, len(headers))
		}
		for name, raw := range headers {
			text, ok := subtitleNullableString(raw)
			if !ok {
				return msHeaders, false
			}
			media.RequiredHTTPHeaders[name] = text
		}
		return msHeaders, true
	case strings.EqualFold(key, "MediaStreams"):
		if value == nil {
			media.MediaStreams = nil
			return msStreams, true
		}
		streams, isList := value.([]any)
		if !isList {
			return msStreams, false
		}
		if len(streams) == 0 {
			media.MediaStreams = []transcode.Stream{}
			return msStreams, true
		}
		reused := media.MediaStreams[:cap(media.MediaStreams)]
		if missing := len(streams) - len(reused); missing > 0 {
			reused = append(reused, make([]transcode.Stream, missing)...)
		}
		media.MediaStreams = reused[:len(streams)]
		for index, entry := range streams {
			if fields, isMap := entry.(map[string]any); entry != nil && (!isMap || !webSubtitleStream(fields, &media.MediaStreams[index])) {
				return msStreams, false
			}
		}
		return msStreams, true
	}
	return 0, true
}

// subtitleNullableString maps null to empty and rejects every other non-string.
func subtitleNullableString(value any) (string, bool) {
	if value == nil {
		return "", true
	}
	text, ok := value.(string)
	return text, ok
}

// subtitleInt reads an integer: a string or fraction is an error, and present
// reports a non-null value so a *int target keeps nil for an explicit null.
func subtitleInt(value any) (number int64, present, ok bool) {
	if value == nil {
		return 0, false, true
	}
	if jsonNumber, isNumber := value.(json.Number); isNumber {
		parsed, err := jsonNumber.Int64()
		return parsed, true, err == nil
	}
	float, isFloat := value.(float64)
	if !isFloat || float != math.Trunc(float) || float < -1<<53 || float > 1<<53 {
		return 0, true, false
	}
	return int64(float), true, true
}

// webSubtitleStream fills the stream fields the source key and track builder
// read; a bad string, integer or bool rejects the whole source.
func webSubtitleStream(obj map[string]any, stream *transcode.Stream) bool {
	return decodeSubtitleObject(obj, stream, applySubtitleStream)
}

// applySubtitleStream writes one consumed stream field. bit is zero for an
// unconsumed key.
func applySubtitleStream(stream *transcode.Stream, key string, value any) (uint16, bool) {
	for index, field := range []struct {
		name string
		dst  *string
	}{{"Type", &stream.Type}, {"Codec", &stream.Codec}, {"Profile", &stream.Profile},
		{"DeliveryUrl", &stream.DeliveryURL}, {"DeliveryMethod", &stream.DeliveryMethod}} {
		if !strings.EqualFold(key, field.name) {
			continue
		}
		bit := uint16(1) << index
		if value == nil {
			return bit, true
		}
		text, ok := subtitleNullableString(value)
		*field.dst = text
		return bit, ok
	}
	for index, field := range []struct {
		name string
		dst  *int
	}{{"Index", &stream.Index}, {"BitDepth", &stream.BitDepth}, {"Width", &stream.Width},
		{"Height", &stream.Height}, {"Channels", &stream.Channels}, {"SampleRate", &stream.SampleRate}} {
		if !strings.EqualFold(key, field.name) {
			continue
		}
		bit := uint16(1) << (5 + index)
		if value == nil {
			return bit, true
		}
		number, _, ok := subtitleInt(value)
		*field.dst = int(number)
		return bit, ok
	}
	if !strings.EqualFold(key, "IsExternal") {
		return 0, true
	}
	if value == nil {
		return streamExternalBit, true
	}
	flag, ok := value.(bool)
	stream.IsExternal = flag
	return streamExternalBit, ok
}

// Only a PlaybackInfo negotiation may probe upstream subtitle delivery.
// Listing a library projects already-ready results, and opening an item detail
// page fetches no subtitle document on its own.
func subtitleDetailRequest(method string, route proxyRoute) bool {
	return route.kind == routePlaybackInfo
}

func (s *Server) filterWebSubtitles(ctx context.Context, ex *proxyExchange, value any, playbackResponse bool) {
	// One small deadline bounds all sources in the response, including probes.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	scope := s.newWebSubtitleScope(ex.session)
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
					ready := s.prepareWebSubtitleSource(ctx, rw, scope, media, id, playID, probe && i < 4, playbackResponse && isInfo, options)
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

func (s *Server) prepareWebSubtitleSource(ctx context.Context, rw proxyRewriter, scope *webSubtitleScope, obj map[string]any, itemID, playID string, probe, info bool, options *playbackOptions) bool {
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
	input, paths := s.webSubtitleInput(rw, obj, media, itemID, playID)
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
	// Authority is bound to this call only: a reused answer must never reach a
	// worker, a job or a grant, which keep their own checks.
	selection.Authority = s.webSubtitleAuthority(rw, scope, input, paths)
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

// webSubtitleInput builds the projection input. Its checks are stored on the
// job and the grant, so they always verify current authority; the per-call
// reuse lives in webSubtitleAuthority instead.
func (s *Server) webSubtitleInput(rw proxyRewriter, obj map[string]any, media transcode.MediaSource, itemID, playID string) (subtitles.Input, map[int]string) {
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
		decision, err := s.store.CheckPathPolicy(ctx, http.MethodGet, delivery.Path)
		if err != nil || !decision.Allowed {
			return false
		}
		runtime, err := s.store.LoadDefaultUpstreamRuntime(ctx)
		if err != nil {
			return false
		}
		current, err := s.selectUpstreamSnapshot(ctx, runtime, http.MethodGet, delivery.Path, false)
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
	return input, paths
}

// webSubtitleAuthority answers one projection's authorization with the checks
// this request already performed. The session and route rules are read once
// per request; each delivery path still gets its own policy check because the
// decision is per URL. Nothing returned here is stored by the manager.
func (s *Server) webSubtitleAuthority(rw proxyRewriter, scope *webSubtitleScope, input subtitles.Input, paths map[int]string) *subtitles.Authority {
	if s.cfg.Subtitles == nil {
		return nil
	}
	return &subtitles.Authority{
		Valid: func(ctx context.Context) bool {
			if scope == nil {
				return input.Valid(ctx)
			}
			return scope.authorized(ctx, rw.upstream)
		},
		ValidTrack: func(ctx context.Context, track subtitles.Track) bool {
			if scope == nil {
				return input.ValidTrack(ctx, track)
			}
			delivery, ok := rw.webSubtitleDeliveryURL(input.ItemID, paths[track.Index])
			return ok && scope.allowsTrack(ctx, rw.upstream, delivery.Path)
		},
	}
}

// sameSubtitleBinding compares what identifies the upstream origin and
// account for caption reuse: server, backend user, routed endpoint and its
// current address, and authentication generation. All of them are part of the
// authority the bytes were prepared under, so a rotated credential or a
// delivery path routed to a different endpoint blocks them even though the
// artifact still exists.
func sameSubtitleBinding(current, captured upstreamRequestSnapshot) bool {
	return current.serverID == captured.serverID && current.userID == captured.userID &&
		current.endpointKey == captured.endpointKey && current.baseURL == captured.baseURL &&
		current.generation == captured.generation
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
