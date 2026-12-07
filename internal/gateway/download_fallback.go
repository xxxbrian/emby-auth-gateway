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

func (s *Server) tryDownloadDirectStreamFallback(ex *proxyExchange) (upstreamResult, error) {
	if ex.route.kind != routeDownload {
		return upstreamResult{}, errDownloadFallbackUnavailable
	}
	r, gatewayToken, itemID := ex.r, ex.clientToken, ex.route.itemID
	ctx := r.Context()
	mediaSourceID := strings.TrimSpace(r.URL.Query().Get("MediaSourceId"))
	_, escapedItemPath, _ := strings.Cut(strings.TrimPrefix(ex.route.escapedRel, "/"), "/")
	escapedItemID, _, _ := strings.Cut(escapedItemPath, "/")
	playback, upstream, err := s.fetchDownloadPlaybackInfo(ctx, escapedItemID, mediaSourceID, ex.upstream)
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
	reference, err := ex.forUpstream(upstream).rewriter().downloadMediaReference(source.DirectStreamURL, itemID, source.ID)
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
			decision, err := s.policy.CheckPathPolicy(ctx, r.Method, reference.Path)
			if err != nil || !decision.Allowed {
				return nil, errDownloadFallbackUnavailable
			}
			target, err := ex.rewriterFor(current).proxyURL(reference.EscapedPath(), reference.RawQuery)
			if err != nil {
				return nil, err
			}
			ctx := s.withRedirectPathPolicy(ctx, current.baseURL)
			return s.newUpstreamRequest(withRedirectCredentialTokens(ctx, gatewayToken, upstream.token, current.token), r.Method, target, nil, r.Header, required, current)
		},
		audit: ex.refreshAudit("during download fallback", ""),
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

func (s *Server) fetchDownloadPlaybackInfo(ctx context.Context, escapedItemID, mediaSourceID string, upstream upstreamRequestSnapshot) (embyPlaybackInfoResponseDTO, upstreamRequestSnapshot, error) {
	var playback embyPlaybackInfoResponseDTO
	itemID, err := url.PathUnescape(escapedItemID)
	if err != nil {
		return playback, upstream, err
	}
	rel := "/Items/" + itemID + "/PlaybackInfo"
	escapedRel := "/Items/" + escapedItemID + "/PlaybackInfo"
	result, err := s.doUpstreamWithRefresh(ctx, upstream, upstreamCall{
		build: func(current upstreamRequestSnapshot, _ bool) (*http.Request, error) {
			decision, err := s.policy.CheckPathPolicy(ctx, http.MethodPost, rel)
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
			target, err := backendURL(current.baseURL, escapedRel)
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

func (rw proxyRewriter) downloadMediaReference(raw, itemID, mediaSourceID string) (*url.URL, error) {
	reference := rw.rewriteMediaReference(raw, false)
	parsed, err := url.Parse(reference)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || parsed.Fragment != "" {
		return nil, errDownloadFallbackUnavailable
	}
	mediaPath, ok := relativeMediaPath(parsed, rw.publicBase)
	escapedPath := parsed.EscapedPath()
	decoded, valid := validateEscapedRequestPath(escapedPath)
	if !ok || mediaPath != escapedPath || !valid {
		return nil, errDownloadFallbackUnavailable
	}
	parts := strings.Split(strings.TrimPrefix(decoded, "/"), "/")
	if len(parts) < 3 || parts[1] != itemID {
		return nil, errDownloadFallbackUnavailable
	}
	if signedSourceID := parsed.Query().Get("MediaSourceId"); signedSourceID != "" && signedSourceID != mediaSourceID {
		return nil, errDownloadFallbackUnavailable
	}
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
