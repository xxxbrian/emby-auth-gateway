package gateway

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
)

func mediaModeForRequest(r *http.Request, rel string) string {
	lower := strings.ToLower(rel)
	if strings.HasSuffix(lower, ".m3u8") || strings.HasSuffix(lower, ".ts") || hasHLSSegment(lower) {
		return observe.MediaHLS
	}
	if r != nil && strings.TrimSpace(r.Header.Get("Range")) != "" {
		return observe.MediaRange
	}
	return observe.MediaDirect
}

// hasHLSSegment matches an exact hls/hls1 path segment. Emby serves fMP4
// segments as /Videos/{id}/hls1/.../{n}.m4s, which carry no other HLS marker.
func hasHLSSegment(lowerRel string) bool {
	for _, segment := range strings.Split(strings.Trim(lowerRel, "/"), "/") {
		if segment == "hls" || segment == "hls1" {
			return true
		}
	}
	return false
}

func mediaItemIDForRequest(rel string) string {
	parts := strings.Split(strings.Trim(rel, "/"), "/")
	if len(parts) < 2 {
		return ""
	}
	// Audio is a media route like Videos/Items; without it every music
	// transfer ends with an empty item ID and is dropped from attribution.
	switch {
	case strings.EqualFold(parts[0], "Videos"), strings.EqualFold(parts[0], "Items"), strings.EqualFold(parts[0], "Audio"):
		return strings.TrimSpace(parts[1])
	default:
		return ""
	}
}

type mediaResponse struct {
	response *http.Response
	reader   io.Reader
	length   int64
	kind     proxyResponseKind
}

func (s *Server) writeMediaResponseOrAbort(ex *proxyExchange, media mediaResponse) {
	w, resp := ex.w, media.response
	s.clearMediaWriteDeadlineNow(ex, resp)
	owner, wrapped := resp.Body.(*onceReadCloser)
	var base []byte
	if s.mediaBuffer != nil && wrapped && media.reader == nil {
		base = make([]byte, mediaCopyBufferSize)
	}

	ctx, release := s.mediaGate.begin(ex.r.Context(), ex.mediaGeneration)
	if release == nil {
		panic(http.ErrAbortHandler)
	}
	defer release()

	var synchronousSource *onceReadCloser
	if wrapped {
		defer owner.Close()
		if base == nil {
			synchronousSource = owner
		}
	}
	defer interruptMediaIO(ctx, w, synchronousSource)()
	if ctx.Err() != nil {
		panic(http.ErrAbortHandler)
	}
	commitProxyResponseHeaders(ex, resp, media.kind)
	copyExchange := *ex
	copyExchange.r = ex.r.WithContext(ctx)
	if base != nil {
		s.copyBufferedMediaResponseOrAbort(&copyExchange, resp, owner, base)
		return
	}

	src := media.reader
	if src == nil {
		src = resp.Body
	}
	setContentLength(w.Header(), media.length)
	w.WriteHeader(resp.StatusCode)
	s.copyMediaReaderOrAbort(&copyExchange, src, media.length, resp.StatusCode)
}

func (s *Server) copyBufferedMediaResponseOrAbort(ex *proxyExchange, resp *http.Response, owner *onceReadCloser, base []byte) {
	result := s.copyBufferedMediaResponse(ex, resp, owner, base)
	if result.Err == nil {
		return
	}
	if ex.r.Context().Err() == nil {
		if s.mediaBufferHooks != nil && s.mediaBufferHooks.beforeFailureAudit != nil {
			s.mediaBufferHooks.beforeFailureAudit()
		}
		s.auditMediaCopyFailure(ex, resp.StatusCode, result)
	}
	panic(http.ErrAbortHandler)
}

func (s *Server) copyBufferedMediaResponse(ex *proxyExchange, resp *http.Response, owner *onceReadCloser, base []byte) (result mediaCopyResult) {
	w, r, rel, session := ex.w, ex.r, ex.route.rel, ex.session
	mediaMode := mediaModeForRequest(r, rel)
	method := ""
	if r != nil {
		method = r.Method
	}

	request, live := s.registerMediaBufferRequest(rel, session, mediaMode, ex.mediaSource)
	var handle *telemetry.TransferHandle
	result = mediaCopyResult{Err: errMediaBufferCopyInvariant, InvariantObserved: true}
	defer func() { s.finishBufferedMediaResponse(r, request, live, handle, &result) }()
	defer owner.Close()
	if s.meter != nil {
		meta := telemetry.TransferMeta{
			ItemID:    mediaItemIDForRequest(rel),
			SourceRef: ex.mediaSource,
			SessionID: sessionTokenHash(session),
			UserID:    sessionGatewayUserID(session),
			Username:  sessionUsername(session),
			Device:    sessionDevice(session),
			MediaMode: mediaMode,
			Method:    method,
		}
		if live != nil {
			meta.MediaBuffer = &telemetry.MediaBufferReference{BootID: live.identity.BootID, StreamID: live.identity.StreamID}
		}
		handle = s.meter.BeginTransfer(meta)
		if live != nil {
			live.bindTransfer(handle)
		}
	}

	var liveRead, liveWritten *atomic.Int64
	if live != nil {
		liveRead, liveWritten = live.byteFallbacks()
	}
	dst := newCountedWriterWithLive(w, s.meter, handle, liveWritten)
	src := newCountedReaderWithLive(owner, s.meter, handle, liveRead)
	setContentLength(w.Header(), resp.ContentLength)
	w.WriteHeader(resp.StatusCode)
	if s.mediaBufferHooks != nil && s.mediaBufferHooks.afterHeaderCommit != nil {
		s.mediaBufferHooks.afterHeaderCommit()
	}
	return copyBufferedMediaBody(r.Context(), dst, src, owner, base, request, resp.ContentLength)
}

func (s *Server) finishBufferedMediaResponse(r *http.Request, request *mediaBufferRequest, live *mediaBufferLiveState, handle *telemetry.TransferHandle, result *mediaCopyResult) {
	var completion telemetry.MediaBufferCompletion
	defer func() {
		if handle != nil {
			handle.End(transferError(r, result.Err))
		}
		if !completion.CompletedAt.IsZero() {
			s.mediaBufferLive.OfferCompletion(completion)
		}
	}()
	if live != nil && result.Err == errMediaBufferCopyInvariant {
		live.setLifecycle(telemetry.MediaBufferLifecycleClosing)
		live.setProducer(telemetry.MediaBufferProducerDone)
		live.setConsumer(telemetry.MediaBufferConsumerDone)
		live.setWritingPreTerminal(0)
		result.BytesRead, result.BytesWritten = live.MediaBufferLiveBytes()
	}
	terminalSnapshot, completedAt, closeErr := request.closeAndCaptureTerminal(live)
	if closeErr != nil {
		result.InvariantObserved = true
		result.Err = errors.Join(result.Err, closeErr)
		if result.Direction == "" {
			result.Direction = mediaDirectionUpstream
		}
	}
	if live != nil {
		completion = telemetry.MediaBufferCompletion{
			Terminal:          terminalSnapshot,
			Outcome:           string(classifyMediaCopyOutcome(*result)),
			InvariantObserved: result.InvariantObserved,
			BytesRead:         result.BytesRead,
			BytesWritten:      result.BytesWritten,
			CompletedAt:       completedAt,
		}
	}
}

func (s *Server) registerMediaBufferRequest(rel string, session *domain.Session, mediaMode string, sourceRefs ...string) (registered *mediaBufferRequest, live *mediaBufferLiveState) {
	if s.mediaBufferLive == nil {
		return s.mediaBuffer.register(), nil
	}
	var sourceRef string
	if len(sourceRefs) > 0 {
		sourceRef = sourceRefs[0]
	}
	s.mediaBufferLiveMu.Lock()
	defer s.mediaBufferLiveMu.Unlock()
	request := s.mediaBuffer.register()
	defer func() {
		if registered == nil {
			_, _, _ = request.closeAndCaptureTerminal(live)
		}
	}()
	candidate := newMediaBufferLiveState(mediaBufferLiveIdentity{
		BootID:    s.mediaBufferLive.BootID(),
		StreamID:  request.id,
		UserID:    sessionGatewayUserID(session),
		Username:  sessionUsername(session),
		Device:    sessionDevice(session),
		ItemID:    mediaItemIDForRequest(rel),
		SourceRef: sourceRef,
		MediaMode: mediaMode,
	}, nil)
	if s.mediaBufferHooks != nil && s.mediaBufferHooks.beforeLiveRegister != nil {
		s.mediaBufferHooks.beforeLiveRegister(request.id)
	}
	accepted := s.mediaBufferLive.Register(candidate)
	if !accepted {
		return request, nil
	}
	live = candidate
	request.attachLive(candidate)
	return request, candidate
}

func (s *Server) copyMediaReaderOrAbort(ex *proxyExchange, src io.Reader, expectedLength int64, upstreamStatus int) {
	w, r, rel, session := ex.w, ex.r, ex.route.rel, ex.session
	mediaMode := mediaModeForRequest(r, rel)
	method := ""
	if r != nil {
		method = r.Method
	}
	userID := sessionGatewayUserID(session)
	username := sessionUsername(session)
	sessionID := sessionTokenHash(session)
	device := sessionDevice(session)

	// Live bandwidth: handle with atomics-only I/O (not PhaseEnd ring accounting).
	var handle *telemetry.TransferHandle
	var copyErr error
	if s.meter != nil {
		handle = s.meter.BeginTransfer(telemetry.TransferMeta{
			ItemID:    mediaItemIDForRequest(rel),
			SourceRef: ex.mediaSource,
			SessionID: sessionID,
			UserID:    userID,
			Username:  username,
			Device:    device,
			MediaMode: mediaMode,
			Method:    method,
		})
		defer func() { handle.End(transferError(r, copyErr)) }()
	}
	dst := newCountedWriter(w, s.meter, handle)
	src = newCountedReader(src, s.meter, handle)

	result := copyMediaBody(dst, src, expectedLength)
	copyErr = result.Err
	if result.Err == nil {
		return
	}
	if r.Context().Err() == nil {
		s.auditMediaCopyFailure(ex, upstreamStatus, result)
	}
	panic(http.ErrAbortHandler)
}

// transferError is the error recorded for a finished media transfer. A
// client that went away (seek, stop, closed player) is normal playback
// behaviour, not a gateway failure, and matches how audit logs exclude
// client cancellations.
func transferError(r *http.Request, err error) error {
	if err == nil || r.Context().Err() != nil {
		return nil
	}
	return err
}
