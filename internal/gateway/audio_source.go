package gateway

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/subtitles"
	"github.com/xxxbrian/emby-auth-gateway/internal/transcode"
)

type audioSourceAccess struct {
	server        *Server
	session       Session
	publicBase    string
	upstream      upstreamRequestSnapshot
	token, itemID string
	media         transcode.MediaSource
	mu            sync.Mutex
	reference     string
	headers       map[string]string
	revision      uint64
	etag          string
	// bound pins origin I/O to the captured credential generation and
	// endpoint. Subtitle preparation sets it; audio transcoding leaves it off
	// so a rotation keeps working.
	bound bool
}

func (s *Server) audioSource(ex *proxyExchange, itemID string, media transcode.MediaSource) transcode.Source {
	r, session, upstream := ex.r, ex.session, ex.upstream
	access := s.newAudioSourceAccess(ex.responseRewriter(), itemID, media)
	open := access.open
	if s.cfg.Subtitles != nil && s.isSubtitleWebRequest(r, session) {
		// Optional capture consumes exactly what the existing audio worker
		// reads. Native and feature-disabled source readers remain unchanged.
		open = func(ctx context.Context, offset, length int64) (io.ReadCloser, context.Context, error) {
			body, copyCtx, err := access.open(ctx, offset, length)
			if err != nil {
				return nil, nil, err
			}
			current, _ := body.(*audioSourceBody)
			etag := ""
			if current != nil {
				etag = current.etag
			}
			if strings.HasPrefix(etag, "\"") && strings.HasSuffix(etag, "\"") {
				key := subtitles.SourceGenerationKey(subtitleSourceKey(upstream, itemID, media), etag)
				return s.cfg.Subtitles.CaptureSource(key, offset, body), copyCtx, nil
			}
			return body, copyCtx, nil
		}
	}
	return transcode.Source{Media: media, Open: open, Valid: access.valid}
}

func (s *Server) newAudioSourceAccess(rw proxyRewriter, itemID string, media transcode.MediaSource) *audioSourceAccess {
	return &audioSourceAccess{
		server: s, session: *rw.session, publicBase: rw.publicBase, upstream: rw.upstream, token: rw.clientToken,
		itemID: itemID, media: media, headers: media.RequiredHTTPHeaders, reference: rw.rewriteMediaReference(media.DirectStreamURL, false),
	}
}

func (a *audioSourceAccess) valid(ctx context.Context) bool {
	session, err := a.server.store.FindSessionByTokenHash(ctx, a.session.GatewayTokenHash)
	return err == nil && session.Active(time.Now().UTC())
}

func (a *audioSourceAccess) snapshot(ctx context.Context) (upstreamRequestSnapshot, error) {
	if !a.valid(ctx) {
		return upstreamRequestSnapshot{}, transcode.ErrSource
	}
	runtime, err := a.server.upstreamAuth.Ensure(ctx)
	if err != nil {
		return upstreamRequestSnapshot{}, transcode.ErrSource
	}
	upstream, err := upstreamRequestSnapshotFromRuntimeEndpoint(runtime, a.upstream.endpointKey)
	if err != nil || upstream.serverID != a.upstream.serverID || upstream.userID != a.upstream.userID || upstream.baseURL != a.upstream.baseURL {
		return upstreamRequestSnapshot{}, transcode.ErrSource
	}
	// Subtitle work is authorized for one credential generation. Audio keeps
	// following a rotation; prepared captions must not be fetched with a
	// credential the projection never checked.
	if a.bound && !sameSubtitleBinding(upstream, a.upstream) {
		return upstreamRequestSnapshot{}, transcode.ErrSource
	}
	return upstream, nil
}

// validSubtitle requires an active session and the exact captured binding.
func (a *audioSourceAccess) validSubtitle(ctx context.Context) bool {
	if !a.valid(ctx) {
		return false
	}
	runtime, err := a.server.store.LoadDefaultUpstreamRuntime(ctx)
	if err != nil {
		return false
	}
	current, err := upstreamRequestSnapshotFromRuntimeEndpoint(runtime, a.upstream.endpointKey)
	return err == nil && sameSubtitleBinding(current, a.upstream)
}

// openBound is open for subtitle work, where every attempt including a retry
// must still match the captured binding.
func (a *audioSourceAccess) openBound(ctx context.Context, offset, length int64) (io.ReadCloser, context.Context, error) {
	if !a.bound {
		return nil, nil, transcode.ErrSource
	}
	return a.open(ctx, offset, length)
}

func (a *audioSourceAccess) refresh(ctx context.Context, upstream upstreamRequestSnapshot, revision uint64) (upstreamRequestSnapshot, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if revision != a.revision {
		return upstream, nil
	}
	info, upstream, err := a.server.fetchDownloadPlaybackInfo(ctx, url.PathEscape(a.itemID), a.media.ID, upstream)
	if err != nil {
		return upstream, transcode.ErrSource
	}
	source, ok := selectDownloadMediaSource(info.MediaSources, a.media.ID)
	if !ok || source.Size != nil && *source.Size != a.media.Size {
		return upstream, transcode.ErrSource
	}
	rw := proxyRewriter{session: &a.session, upstream: upstream, clientToken: a.token, publicBase: a.publicBase, serverID: a.server.cfg.GatewayServerID}
	a.reference = rw.rewriteMediaReference(source.DirectStreamURL, false)
	a.headers = source.RequiredHTTPHeaders
	a.revision++
	return upstream, nil
}

func (a *audioSourceAccess) open(ctx context.Context, offset, length int64) (io.ReadCloser, context.Context, error) {
	if offset < 0 || length <= 0 || length > a.media.Size-offset {
		return nil, nil, transcode.ErrSource
	}
	generation := a.server.mediaGate.generation.Load()
	upstream, err := a.snapshot(ctx)
	if err != nil {
		return nil, nil, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		a.mu.Lock()
		reference, headers, revision := a.reference, a.headers, a.revision
		a.mu.Unlock()
		parsed, err := url.Parse(reference)
		if err != nil || parsed.IsAbs() || parsed.Host != "" || !strings.HasPrefix(strings.ToLower(parsed.Path), "/videos/"+strings.ToLower(a.itemID)+"/") {
			return nil, nil, transcode.ErrSource
		}
		if attempt == 0 {
			if raw := parsed.Query().Get("exp"); raw != "" {
				if expires, e := strconv.ParseInt(raw, 10, 64); e == nil && expires < time.Now().Add(30*time.Second).Unix() {
					if upstream, err = a.refresh(ctx, upstream, revision); err != nil {
						return nil, nil, err
					}
					continue
				}
			}
		}
		decision, err := a.server.store.CheckPathPolicy(ctx, http.MethodGet, parsed.Path)
		if err != nil || !decision.Allowed {
			return nil, nil, transcode.ErrSource
		}
		rw := proxyRewriter{session: &a.session, upstream: upstream, clientToken: a.token, publicBase: a.publicBase, serverID: a.server.cfg.GatewayServerID}
		target, err := rw.proxyURL(parsed.EscapedPath(), parsed.RawQuery)
		if err != nil {
			return nil, nil, transcode.ErrSource
		}
		extra := http.Header{}
		for name, value := range headers {
			if validDownloadRequiredHeader(name, value) {
				extra.Set(name, value)
			}
		}
		extra.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
		request, err := a.server.newUpstreamRequest(withRedirectCredentialTokens(ctx, a.token, upstream.token), http.MethodGet, target, nil, nil, extra, upstream)
		if err != nil {
			return nil, nil, transcode.ErrSource
		}
		response, err := a.server.doUpstream(nil, request)
		if err != nil {
			return nil, nil, transcode.ErrSource
		}
		if attempt == 0 && (response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden) {
			status := response.StatusCode
			_ = response.Body.Close()
			if status == http.StatusUnauthorized {
				refreshed, ok, _ := a.server.refreshAndAudit(ctx, upstream, nil)
				if !ok {
					return nil, nil, transcode.ErrSource
				}
				upstream = refreshed
			}
			if upstream, err = a.refresh(ctx, upstream, revision); err != nil {
				return nil, nil, err
			}
			continue
		}
		good := false
		if response.StatusCode == http.StatusPartialContent {
			var start, end, size int64
			if n, e := fmt.Sscanf(response.Header.Get("Content-Range"), "bytes %d-%d/%d", &start, &end, &size); e == nil && n == 3 && start == offset && end >= offset+length-1 && size == a.media.Size {
				good = true
			}
		}
		if response.StatusCode == http.StatusOK && offset == 0 && response.ContentLength == a.media.Size {
			good = true
		}
		if !good {
			_ = response.Body.Close()
			return nil, nil, transcode.ErrSource
		}
		etag := response.Header.Get("ETag")
		a.mu.Lock()
		if a.etag != "" && etag != "" && a.etag != etag {
			a.mu.Unlock()
			_ = response.Body.Close()
			return nil, nil, transcode.ErrSource
		}
		copyCtx, release := a.server.mediaGate.begin(ctx, generation)
		if release != nil && a.etag == "" {
			a.etag = etag
		}
		a.mu.Unlock()
		if release == nil {
			_ = response.Body.Close()
			return nil, nil, transcode.ErrSource
		}
		closed := make(chan struct{})
		stop := context.AfterFunc(copyCtx, func() {
			defer close(closed)
			_ = response.Body.Close()
		})
		return &audioSourceBody{
			Reader: io.LimitReader(response.Body, length), body: response.Body, meter: a.server.meter, etag: etag,
			release: func() {
				if !stop() {
					<-closed
				}
				release()
			},
		}, copyCtx, nil
	}
	return nil, nil, transcode.ErrSource
}

type audioSourceBody struct {
	io.Reader
	body    io.Closer
	release func()
	meter   TrafficMeter
	once    sync.Once
	err     error
	etag    string // validator on this response, not the access object's retained validator
}

func (b *audioSourceBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if b.meter != nil && n > 0 {
		b.meter.AddIngress(int64(n))
	}
	return n, err
}
func (b *audioSourceBody) Close() error {
	b.once.Do(func() { b.err = b.body.Close(); b.release() })
	return b.err
}
