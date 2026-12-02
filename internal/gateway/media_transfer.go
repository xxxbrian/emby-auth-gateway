package gateway

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
)

func mediaModeForRequest(r *http.Request, rel string) string {
	lower := strings.ToLower(rel)
	if strings.Contains(lower, "/hls/") || strings.HasSuffix(lower, ".m3u8") || strings.HasSuffix(lower, ".ts") {
		return observe.MediaHLS
	}
	if r != nil && strings.TrimSpace(r.Header.Get("Range")) != "" {
		return observe.MediaRange
	}
	return observe.MediaDirect
}

func mediaItemIDForRequest(rel string) string {
	parts := strings.Split(strings.Trim(rel, "/"), "/")
	if len(parts) < 2 {
		return ""
	}
	if strings.EqualFold(parts[0], "Videos") || strings.EqualFold(parts[0], "Items") {
		return strings.TrimSpace(parts[1])
	}
	return ""
}

func (s *Server) writeMediaResponseOrAbort(w http.ResponseWriter, r *http.Request, rel string, resp *http.Response, session *Session) {
	owner, eligible := resp.Body.(*onceReadCloser)
	if s.mediaBuffer == nil || !eligible {
		setContentLength(w.Header(), resp.ContentLength)
		w.WriteHeader(resp.StatusCode)
		s.copyMediaReaderOrAbort(w, r, rel, resp.Body, resp.ContentLength, resp.StatusCode, session)
		return
	}

	base := make([]byte, mediaCopyBufferSize)
	s.copyBufferedMediaResponseOrAbort(w, r, rel, resp, session, owner, base)
}

func (s *Server) copyBufferedMediaResponseOrAbort(w http.ResponseWriter, r *http.Request, rel string, resp *http.Response, session *Session, owner *onceReadCloser, base []byte) {
	s.beginMediaCopy()
	defer s.endMediaCopy()

	result := s.copyBufferedMediaResponse(w, r, rel, resp, session, owner, base)
	if result.Err == nil {
		return
	}
	if r.Context().Err() == nil {
		if s.mediaBufferHooks != nil && s.mediaBufferHooks.beforeFailureAudit != nil {
			s.mediaBufferHooks.beforeFailureAudit()
		}
		s.auditMediaCopyFailure(r, rel, resp.StatusCode, session, result)
	}
	panic(http.ErrAbortHandler)
}

func (s *Server) copyBufferedMediaResponse(w http.ResponseWriter, r *http.Request, rel string, resp *http.Response, session *Session, owner *onceReadCloser, base []byte) (result mediaCopyResult) {
	mediaMode := mediaModeForRequest(r, rel)
	method := ""
	if r != nil {
		method = r.Method
	}

	request, live := s.registerMediaBufferRequest(rel, session, mediaMode, observedMediaSource(r))
	var handle *telemetry.TransferHandle
	result = mediaCopyResult{Err: errMediaBufferCopyInvariant, InvariantObserved: true}
	defer func() { s.finishBufferedMediaResponse(r, request, live, handle, &result) }()
	defer owner.Close()
	if s.meter != nil {
		meta := telemetry.TransferMeta{
			ItemID:    mediaItemIDForRequest(rel),
			SourceRef: observedMediaSource(r),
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

func (s *Server) registerMediaBufferRequest(rel string, session *Session, mediaMode string, sourceRefs ...string) (registered *mediaBufferRequest, live *mediaBufferLiveState) {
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

func (s *Server) copyMediaReaderOrAbort(w http.ResponseWriter, r *http.Request, rel string, src io.Reader, expectedLength int64, upstreamStatus int, session *Session) {
	// Shared media gate + inflight counter for reconfigure exclusion (not async telemetry).
	s.beginMediaCopy()
	defer s.endMediaCopy()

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
			SourceRef: observedMediaSource(r),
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
		s.auditMediaCopyFailure(r, rel, upstreamStatus, session, result)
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
