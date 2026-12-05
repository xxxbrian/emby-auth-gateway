package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
	"github.com/xxxbrian/emby-auth-gateway/internal/transcode"
)

const reconfigureWAV = "RIFF,\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00" +
	"\x40\x1f\x00\x00\x80\x3e\x00\x00\x02\x00\x10\x00data\x08\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"

func TestForcedReconfigureInterruptsMediaCopy(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"synchronous", "buffered"} {
		for _, wait := range []string{"read", "write", "canceled swap"} {
			t.Run(mode+"/"+wait, func(t *testing.T) {
				meter, store := telemetry.NewByteMeter(), NewMemoryStore()
				cfg := Config{Meter: meter}
				if mode == "buffered" {
					cfg.MediaBuffer = &MediaBuffer{controller: mustMediaBufferCopyController(t, mediaBufferChunkSize)}
				}
				server := NewServer(cfg, store)
				started, interrupted, finish := make(chan struct{}), make(chan struct{}), make(chan struct{})
				finishCopy := sync.OnceFunc(func() { close(finish) })
				interruptWrite := sync.OnceFunc(func() { close(interrupted) })
				body := &reconfigureMediaBody{Reader: strings.NewReader(reconfigureWAV), closed: make(chan struct{}), finish: finish}
				writer := &reconfigureMediaWriter{ResponseRecorder: httptest.NewRecorder()}
				if wait == "write" {
					writer.started, writer.interrupted, writer.interrupt = started, interrupted, interruptWrite
				} else {
					body.started = started
				}
				req := lifecycleGatewayRequest("/emby/Videos/item/stream")
				resp := lifecycleResponse(http.StatusOK, "audio/wav", body)
				resp.ContentLength = int64(len(reconfigureWAV))
				owner := wrapResponseBodyOnce(resp)
				panicked, done := make(chan any, 1), make(chan struct{})
				go func() {
					defer close(done)
					defer func() { panicked <- recover() }()
					defer owner.Close()
					server.writeProxyResponseWithSnapshot(writer, req, "/Videos/item/stream", resp, &Session{}, upstreamRequestSnapshot{}, "", "")
				}()
				t.Cleanup(func() {
					finishCopy()
					interruptWrite()
					_ = owner.Close()
					awaitMediaBufferSignal(t, done)
				})
				awaitMediaBufferSignal(t, started)
				if release, err := server.TryAcquireReconfigure(t.Context(), false); !errors.Is(err, ErrActiveMedia) {
					if release != nil {
						release(false)
					}
					t.Fatalf("non-force gate error = %v, want ErrActiveMedia", err)
				}

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				acquired, swapDone := make(chan any, 1), make(chan struct{})
				defer close(swapDone)
				go func() {
					release, err := server.TryAcquireReconfigure(ctx, true)
					acquired <- err
					if release != nil {
						<-swapDone
						release(true)
					}
				}()
				select {
				case <-body.closed:
				case <-time.After(3 * time.Second):
					t.Fatalf("force did not interrupt the blocked %s copy", wait)
				}
				if got := server.ActiveMediaCopies(); got != 1 {
					t.Fatalf("active copies during cleanup = %d, want 1", got)
				}
				select {
				case result := <-acquired:
					t.Fatalf("gate returned before cleanup: %v", result)
				default:
				}
				if wait == "canceled swap" {
					cancel()
					if err := awaitMediaBufferAny(t, acquired); err != context.Canceled {
						t.Fatalf("gate error = %v, want context.Canceled", err)
					}
					next := &deadlineRecordingWriter{ResponseRecorder: httptest.NewRecorder()}
					fresh := lifecycleResponse(http.StatusOK, "audio/wav", io.NopCloser(strings.NewReader(reconfigureWAV)))
					server.writeProxyResponseWithSnapshot(next, req, "/Videos/item/stream", fresh, &Session{}, upstreamRequestSnapshot{}, "", "")
					if next.Body.String() != reconfigureWAV {
						t.Fatal("canceled swap left admission closed")
					}
				}
				finishCopy()
				if wait != "canceled swap" {
					if err := awaitMediaBufferAny(t, acquired); err != nil {
						t.Fatalf("forced gate error = %v", err)
					}
				}
				if got := awaitMediaBufferAny(t, panicked); got != http.ErrAbortHandler {
					t.Fatalf("panic = %v, want http.ErrAbortHandler", got)
				}
				if body.closes.Load() != 1 || server.ActiveMediaCopies() != 0 || meter.ActiveTransferCount() != 0 {
					t.Fatalf("closes = %d, active copies = %d, active transfers = %d", body.closes.Load(), server.ActiveMediaCopies(), meter.ActiveTransferCount())
				}
				if writer.Code != http.StatusOK || len(store.AuditLogs) != 0 {
					t.Fatalf("status = %d, audits = %+v", writer.Code, store.AuditLogs)
				}
				if server.mediaBuffer != nil {
					assertMediaBufferServerIdle(t, server.mediaBuffer)
				}
			})
		}
	}
}

func TestReconfigureRejectsProxyResponseFromOldGeneration(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"during swap", "after swap", "preflight only"} {
		t.Run(stage, func(t *testing.T) {
			selected, allowResponse := make(chan struct{}), make(chan struct{})
			deliverResponse := sync.OnceFunc(func() { close(allowResponse) })
			t.Cleanup(deliverResponse)
			body := newLifecycleCloseBody(reconfigureWAV, nil)
			server := newLifecycleTestServer(t, lifecycleRoundTripper(func(*http.Request) (*http.Response, error) {
				close(selected)
				<-allowResponse
				return lifecycleResponse(http.StatusOK, "audio/wav", body), nil
			}))
			writer := httptest.NewRecorder()
			panicked := make(chan any, 1)
			go func() {
				defer func() { panicked <- recover() }()
				server.ServeHTTP(writer, lifecycleGatewayRequest("/emby/Videos/item/stream?api_key=gateway-token"))
			}()
			awaitMediaBufferSignal(t, selected)
			release, err := server.TryAcquireReconfigure(t.Context(), stage != "preflight only")
			if err != nil {
				t.Fatal(err)
			}
			defer release(false)
			if stage != "during swap" {
				release(stage == "after swap")
			}
			deliverResponse()
			got := awaitMediaBufferAny(t, panicked)
			if stage == "preflight only" {
				if got != nil || writer.Body.String() != reconfigureWAV || body.closeCount() != 1 {
					t.Fatalf("preflight outcome = %v, bytes = %d, closes = %d", got, writer.Body.Len(), body.closeCount())
				}
				return
			}
			if got != http.ErrAbortHandler {
				t.Fatalf("stale response outcome = %v, want http.ErrAbortHandler", got)
			}
			if writer.Body.Len() != 0 || writer.Header().Get("Content-Type") != "" || body.closeCount() != 1 {
				t.Fatalf("stale response body bytes = %d, headers = %v, closes = %d", writer.Body.Len(), writer.Header(), body.closeCount())
			}
		})
	}
}

func TestAudioSourceOpenRechecksGeneration(t *testing.T) {
	t.Parallel()
	opening, allowResponse := make(chan struct{}), make(chan struct{})
	deliverResponse := sync.OnceFunc(func() { close(allowResponse) })
	t.Cleanup(deliverResponse)
	body := newLifecycleCloseBody(reconfigureWAV, nil)
	server := newLifecycleTestServer(t, lifecycleRoundTripper(func(*http.Request) (*http.Response, error) {
		close(opening)
		<-allowResponse
		resp := lifecycleResponse(http.StatusPartialContent, "audio/wav", body)
		resp.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(reconfigureWAV)-1, len(reconfigureWAV)))
		return resp, nil
	}))
	ex := server.testExchange(nil, lifecycleGatewayRequest("/emby"), "/", testSession())
	ex.upstream, ex.clientToken = testUpstreamSnapshot("http://backend.test/emby"), "gateway-token"
	source := server.audioSource(ex, "item", transcode.MediaSource{ID: "source", Size: int64(len(reconfigureWAV)), DirectStreamURL: "/Videos/item/stream.wav"})
	result := make(chan any, 1)
	go func() {
		reader, err := source.Open(t.Context(), 0, int64(len(reconfigureWAV)))
		if reader != nil {
			_ = reader.Close()
		}
		result <- err
	}()
	awaitMediaBufferSignal(t, opening)
	release, err := server.TryAcquireReconfigure(t.Context(), false)
	if err != nil {
		t.Fatalf("opening audio source held the media gate: %v", err)
	}
	release(true)
	deliverResponse()
	if err := awaitMediaBufferAny(t, result); err != transcode.ErrSource {
		t.Fatalf("stale source error = %v, want ErrSource", err)
	}
	if body.closeCount() != 1 || server.ActiveMediaCopies() != 0 {
		t.Fatalf("source closes = %d, active copies = %d", body.closeCount(), server.ActiveMediaCopies())
	}
}

type reconfigureMediaBody struct {
	io.Reader
	started, closed, finish chan struct{}
	closes                  atomic.Int32
}

func (b *reconfigureMediaBody) Read(p []byte) (int, error) {
	if b.started == nil {
		return b.Reader.Read(p)
	}
	close(b.started)
	<-b.closed
	<-b.finish
	return 0, io.ErrClosedPipe
}

func (b *reconfigureMediaBody) Close() error {
	if b.closes.Add(1) == 1 {
		close(b.closed)
	}
	<-b.finish
	return nil
}

type reconfigureMediaWriter struct {
	*httptest.ResponseRecorder
	started     chan struct{}
	interrupted <-chan struct{}
	interrupt   func()
}

func (w *reconfigureMediaWriter) Write([]byte) (int, error) {
	close(w.started)
	<-w.interrupted
	return 0, os.ErrDeadlineExceeded
}

func (w *reconfigureMediaWriter) SetWriteDeadline(deadline time.Time) error {
	if !deadline.IsZero() && w.interrupt != nil {
		w.interrupt()
	}
	return nil
}
