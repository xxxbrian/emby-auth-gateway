package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

var errDownloadFallbackUnavailable = errors.New("download direct-stream fallback unavailable")

// embyPlaybackInfoRequestDTO is the JSON representation of Emby's official
// MediaBrowser.Model.MediaInfo.PlaybackInfoRequest fields used by this flow.
type embyPlaybackInfoRequestDTO struct {
	ID                 string `json:"Id"`
	UserID             string `json:"UserId"`
	MediaSourceID      string `json:"MediaSourceId,omitempty"`
	EnableDirectPlay   bool   `json:"EnableDirectPlay"`
	EnableDirectStream bool   `json:"EnableDirectStream"`
	EnableTranscoding  bool   `json:"EnableTranscoding"`
	IsPlayback         bool   `json:"IsPlayback"`
}

// embyPlaybackInfoResponseDTO is Emby's official
// MediaBrowser.Model.MediaInfo.PlaybackInfoResponse DTO.
type embyPlaybackInfoResponseDTO struct {
	ErrorCode     *string                  `json:"ErrorCode"`
	MediaSources  []embyMediaSourceInfoDTO `json:"MediaSources"`
	PlaySessionID string                   `json:"PlaySessionId"`
}

// embyMediaSourceInfoDTO projects the official
// MediaBrowser.Model.Dto.MediaSourceInfo fields needed to deliver the source.
type embyMediaSourceInfoDTO struct {
	ID                   string            `json:"Id"`
	Name                 string            `json:"Name"`
	Path                 string            `json:"Path"`
	Protocol             string            `json:"Protocol"`
	RequiredHTTPHeaders  map[string]string `json:"RequiredHttpHeaders"`
	Container            string            `json:"Container"`
	Size                 *int64            `json:"Size"`
	DirectStreamURL      string            `json:"DirectStreamUrl"`
	SupportsDirectPlay   bool              `json:"SupportsDirectPlay"`
	SupportsDirectStream bool              `json:"SupportsDirectStream"`
}

func downloadItemID(method, rel string) (string, bool) {
	if method != http.MethodGet && method != http.MethodHead {
		return "", false
	}
	parts := strings.Split(strings.Trim(rel, "/"), "/")
	if len(parts) != 3 || !strings.EqualFold(parts[0], "Items") || strings.TrimSpace(parts[1]) == "" || !strings.EqualFold(parts[2], "Download") {
		return "", false
	}
	return parts[1], true
}

func (s *Server) tryDownloadDirectStreamFallback(r *http.Request, rel string, session *Session, upstream upstreamRequestSnapshot, gatewayToken string) (upstreamResult, error) {
	itemID, ok := downloadItemID(r.Method, rel)
	if !ok {
		return upstreamResult{}, errDownloadFallbackUnavailable
	}
	ctx := r.Context()
	mediaSourceID := strings.TrimSpace(r.URL.Query().Get("MediaSourceId"))
	playback, upstream, err := s.fetchDownloadPlaybackInfo(ctx, itemID, mediaSourceID, upstream)
	if err != nil {
		return upstreamResult{}, err
	}
	if playback.ErrorCode != nil {
		return upstreamResult{}, errDownloadFallbackUnavailable
	}
	source, ok := selectDownloadMediaSource(playback.MediaSources, mediaSourceID)
	if !ok {
		return upstreamResult{}, errDownloadFallbackUnavailable
	}
	reference, err := s.downloadMediaReference(source.DirectStreamURL, itemID, source.ID, session, upstream, gatewayToken, s.gatewayBaseForRequest(r))
	if err != nil {
		return upstreamResult{}, errDownloadFallbackUnavailable
	}
	required := http.Header{}
	for name, value := range source.RequiredHTTPHeaders {
		if validDownloadRequiredHeader(name, value) {
			required.Set(name, value)
		}
	}
	result, err := s.doUpstreamWithRefresh(ctx, upstream, upstreamCall{
		build: func(current upstreamRequestSnapshot, _ bool) (*http.Request, error) {
			decision, err := s.store.CheckPathPolicy(ctx, r.Method, reference.Path)
			if err != nil || !decision.Allowed {
				return nil, errDownloadFallbackUnavailable
			}
			target, err := s.proxyURL(current, session, reference.EscapedPath(), reference.RawQuery, gatewayToken)
			if err != nil {
				return nil, err
			}
			ctx := s.withRedirectPathPolicy(ctx, current.baseURL)
			return s.newUpstreamRequest(withRedirectCredentialTokens(ctx, gatewayToken, upstream.token, current.token), r.Method, target, nil, r.Header, required, current)
		},
		audit: &refreshAudit{ex: &proxyExchange{server: s, r: r, route: proxyRoute{rel: rel}, session: session}, when: "during download fallback"},
	})
	if err != nil {
		return upstreamResult{}, err
	}
	response := result.resp
	if !downloadFallbackResponseAllowed(response.StatusCode) {
		_ = response.Body.Close()
		return upstreamResult{}, errDownloadFallbackUnavailable
	}
	if response.StatusCode >= http.StatusOK && response.StatusCode < http.StatusMultipleChoices {
		response.Header.Set("Content-Disposition", downloadContentDisposition(source, itemID))
	}
	return result, nil
}

func (s *Server) fetchDownloadPlaybackInfo(ctx context.Context, itemID, mediaSourceID string, upstream upstreamRequestSnapshot) (embyPlaybackInfoResponseDTO, upstreamRequestSnapshot, error) {
	var playback embyPlaybackInfoResponseDTO
	rel := "/Items/" + itemID + "/PlaybackInfo"
	result, err := s.doUpstreamWithRefresh(ctx, upstream, upstreamCall{
		build: func(current upstreamRequestSnapshot, _ bool) (*http.Request, error) {
			decision, err := s.store.CheckPathPolicy(ctx, http.MethodPost, rel)
			if err != nil || !decision.Allowed {
				return nil, errDownloadFallbackUnavailable
			}
			payload, err := json.Marshal(embyPlaybackInfoRequestDTO{
				ID: itemID, UserID: current.userID, MediaSourceID: mediaSourceID,
				EnableDirectPlay: true, EnableDirectStream: true,
			})
			if err != nil {
				return nil, err
			}
			rawTarget, err := backendURL(current.baseURL, rel)
			if err != nil {
				return nil, err
			}
			target, err := url.Parse(rawTarget)
			if err != nil {
				return nil, err
			}
			ctx := s.withRedirectPathPolicy(ctx, current.baseURL)
			return s.newUpstreamRequest(withRedirectCredentialTokens(ctx, current.token), http.MethodPost, target, bytes.NewReader(payload), nil, http.Header{"Content-Type": {"application/json"}}, current)
		},
	})
	if err != nil {
		return playback, result.upstream, err
	}
	response := result.resp
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return playback, result.upstream, errDownloadFallbackUnavailable
	}
	data, err := decodeRewritableBody(response, proxyJSONLimit)
	if err != nil {
		return playback, result.upstream, err
	}
	err = json.Unmarshal(data, &playback)
	return playback, result.upstream, err
}

func selectDownloadMediaSource(sources []embyMediaSourceInfoDTO, requestedID string) (embyMediaSourceInfoDTO, bool) {
	for _, source := range sources {
		if requestedID != "" && source.ID != requestedID {
			continue
		}
		if strings.TrimSpace(source.DirectStreamURL) == "" || (!source.SupportsDirectPlay && !source.SupportsDirectStream) {
			if requestedID != "" {
				return embyMediaSourceInfoDTO{}, false
			}
			continue
		}
		return source, true
	}
	return embyMediaSourceInfoDTO{}, false
}

func (s *Server) downloadMediaReference(raw, itemID, mediaSourceID string, session *Session, upstream upstreamRequestSnapshot, gatewayToken, publicGatewayBase string) (*url.URL, error) {
	reference := rewriteMediaReference(raw, session, upstream, gatewayToken, publicGatewayBase, s.cfg.GatewayServerID, false)
	parsed, err := url.Parse(reference)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || parsed.Fragment != "" {
		return nil, errDownloadFallbackUnavailable
	}
	mediaPath, ok := relativeMediaPath(parsed, publicGatewayBase)
	if !ok || mediaPath != parsed.EscapedPath() || !validRequestPath(&http.Request{URL: parsed}) {
		return nil, errDownloadFallbackUnavailable
	}
	parts := strings.Split(strings.TrimPrefix(parsed.Path, "/"), "/")
	if len(parts) < 3 || parts[1] != itemID {
		return nil, errDownloadFallbackUnavailable
	}
	if signedSourceID := parsed.Query().Get("MediaSourceId"); signedSourceID != "" && signedSourceID != mediaSourceID {
		return nil, errDownloadFallbackUnavailable
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawPath = strings.TrimRight(parsed.RawPath, "/")
	return parsed, nil
}

func downloadFallbackResponseAllowed(status int) bool {
	return status >= http.StatusOK && status < http.StatusMultipleChoices || status == http.StatusNotModified || status == http.StatusRequestedRangeNotSatisfiable
}

func validDownloadRequiredHeader(name, value string) bool {
	if name == "" || protectedDownloadRequestHeader(name) || strings.ContainsAny(value, "\r\n") {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c))) {
			return false
		}
	}
	return true
}

func protectedDownloadRequestHeader(name string) bool {
	if isHopHeader(name) {
		return true
	}
	switch strings.ToLower(name) {
	case "accept-encoding", "authorization", "content-length", "host", "if-match", "if-modified-since", "if-none-match", "if-range", "if-unmodified-since", "range", "x-emby-authorization", "x-emby-token", "x-mediabrowser-token":
		return true
	default:
		return false
	}
}

func downloadContentDisposition(source embyMediaSourceInfoDTO, itemID string) string {
	name := sanitizeDownloadFilename(source.Name)
	if name == "" {
		name = itemID
	}
	container := strings.TrimSpace(source.Container)
	if validDownloadContainer(container) && !strings.HasSuffix(strings.ToLower(name), "."+strings.ToLower(container)) {
		name += "." + container
	}
	if value := mime.FormatMediaType("attachment", map[string]string{"filename": name}); value != "" {
		return value
	}
	return "attachment"
}

func sanitizeDownloadFilename(name string) string {
	name = strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || unicode.IsControl(r) {
			return '_'
		}
		return r
	}, strings.TrimSpace(name))
	name = strings.TrimRight(name, " .")
	for len(name) > 220 {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	return strings.TrimRight(name, " .")
}

func validDownloadContainer(container string) bool {
	if container == "" || len(container) > 16 {
		return false
	}
	for _, r := range container {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}
