package gateway

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
	"github.com/xxxbrian/emby-auth-gateway/internal/transcode"
)

const reconfigureWAV = "RIFF,\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00" +
	"\x40\x1f\x00\x00\x80\x3e\x00\x00\x02\x00\x10\x00data\x08\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"

func TestForcedReconfigureInterruptsMediaCopy(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"synchronous/read", "synchronous/write", "buffered/read", "buffered/write"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { checkForcedMediaCopy(t, name) })
		})
	}
}

func checkForcedMediaCopy(t *testing.T, name string) {
	body := &mediaBufferServerJoinBody{
		optionalRead: make(chan struct{}), closed: make(chan struct{}),
		closeObserved: make(chan struct{}), allowReturn: make(chan struct{}),
	}
	finish := sync.OnceFunc(func() { close(body.allowReturn) })
	defer finish()
	deadline, expire := context.WithCancel(t.Context())
	defer expire()
	writeBlocked := strings.HasSuffix(name, "/write")
	writer := &mediaBufferServerFailureWriter{readBlocked: deadline.Done(), err: io.ErrClosedPipe}
	if writeBlocked {
		body.firstChunk = reconfigureWAV
		writer.expire = func() { expire(); <-body.allowReturn }
	}
	server := newLifecycleTestServer(t, lifecycleRoundTripper(func(*http.Request) (*http.Response, error) {
		return lifecycleResponse(http.StatusOK, "audio/wav", body), nil
	}))
	meter := telemetry.NewByteMeter()
	server.meter = meter
	if strings.HasPrefix(name, "buffered/") {
		server.mediaBuffer = mustMediaBufferCopyController(t, mediaBufferChunkSize)
	}
	panicked, acquired := serveReconfigureMedia(server, writer), make(chan error, 1)
	synctest.Wait()
	go func() { acquired <- forceMediaSwap(t.Context(), server) }()
	synctest.Wait()
	if (writeBlocked && deadline.Err() == nil) || (!writeBlocked && body.closes != 1) || server.ActiveMediaCopies() != 1 || len(acquired) != 0 {
		t.Fatalf("write deadline = %v, closes = %d, active copies = %d, gate returned = %t", deadline.Err(), body.closes, server.ActiveMediaCopies(), len(acquired) != 0)
	}
	finish()
	if err := <-acquired; err != nil {
		t.Fatalf("forced gate error = %v", err)
	}
	abort := <-panicked
	audits := len(server.audits.(*MemoryStore).AuditLogs)
	if abort != http.ErrAbortHandler || body.closes != 1 || server.ActiveMediaCopies() != 0 || meter.ActiveTransferCount() != 0 || audits != 0 {
		t.Fatalf("outcome = %v, closes = %d, copies = %d, transfers = %d, audits = %d", abort, body.closes, server.ActiveMediaCopies(), meter.ActiveTransferCount(), audits)
	}
	if server.mediaBuffer != nil {
		assertMediaBufferServerIdle(t, server.mediaBuffer)
	}
}

func serveReconfigureMedia(server *Server, writer http.ResponseWriter) <-chan any {
	outcome := make(chan any, 1)
	go func() {
		defer func() { outcome <- recover() }()
		server.ServeHTTP(writer, lifecycleGatewayRequest("/emby/Videos/item/stream?api_key=gateway-token"))
	}()
	return outcome
}

func forceMediaSwap(ctx context.Context, server *Server) error {
	release, err := server.TryAcquireReconfigure(ctx, true)
	if release != nil {
		release(true)
	}
	return err
}

func TestReconfigureRejectsProxyAndAudioFromOldGeneration(t *testing.T) {
	selected, refreshing := make(chan struct{}), make(chan struct{})
	refreshCtx, deliverRefresh := context.WithCancel(t.Context())
	defer deliverRefresh()
	proxyBody, original := newLifecycleCloseBody(reconfigureWAV, nil), newLifecycleCloseBody(reconfigureWAV, nil)
	size := int64(len(reconfigureWAV))
	var openRange func(int64)
	server := newLifecycleTestServer(t, lifecycleRoundTripper(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.URL.Path == "/emby/Items/item/PlaybackInfo":
			close(refreshing)
			<-refreshCtx.Done()
			return lifecycleResponse(http.StatusBadGateway, "", http.NoBody), nil
		case req.Header.Get("Range") == "bytes=0-0":
			return lifecycleResponse(http.StatusForbidden, "", http.NoBody), nil
		case req.Header.Get("Range") == "":
			close(selected)
			<-refreshCtx.Done()
			return lifecycleResponse(http.StatusOK, "audio/wav", proxyBody), nil
		}
		openRange(1)
		select {
		case <-refreshing:
		case <-refreshCtx.Done():
			return nil, refreshCtx.Err()
		}
		resp := lifecycleResponse(http.StatusPartialContent, "audio/wav", original)
		resp.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", size-1, size))
		resp.Header.Set("ETag", `"original"`)
		return resp, nil
	}))
	ex := server.testExchange(nil, lifecycleGatewayRequest("/emby"), "/", testSession())
	ex.upstream, ex.clientToken = testUpstreamSnapshot("http://backend.test/emby"), "gateway-token"
	access := server.newAudioSourceAccess(ex.responseRewriter(), "item", transcode.MediaSource{ID: "source", Size: size, DirectStreamURL: "/Videos/item/stream.wav"})
	result := make(chan any, 2)
	openRange = func(length int64) {
		go func() {
			reader, _, err := access.open(t.Context(), 0, length)
			if reader != nil {
				_ = reader.Close()
			}
			result <- err
		}()
	}
	writer := httptest.NewRecorder()
	proxyOutcome := serveReconfigureMedia(server, writer)
	awaitMediaBufferSignal(t, selected)
	openRange(size)
	waitForAudioValidator(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := forceMediaSwap(ctx, server); err != nil {
		t.Fatalf("force waited on PlaybackInfo: %v (active copies = %d, original closes = %d)", err, server.ActiveMediaCopies(), original.closeCount())
	}
	deliverRefresh()
	if abort := awaitMediaBufferAny(t, proxyOutcome); abort != http.ErrAbortHandler || writer.Body.Len() != 0 || proxyBody.closeCount() != 1 || writer.Header().Get("Content-Type") != "" {
		t.Fatalf("proxy outcome = %v, bytes = %d, closes = %d, type = %q", abort, writer.Body.Len(), proxyBody.closeCount(), writer.Header().Get("Content-Type"))
	}
	for range 2 {
		if err := awaitMediaBufferAny(t, result); err != transcode.ErrSource {
			t.Fatalf("stale source error = %v, want ErrSource", err)
		}
	}
	if original.closeCount() != 1 || access.etag != "" || server.ActiveMediaCopies() != 0 {
		t.Fatalf("original closes = %d, retained validator = %q, active copies = %d", original.closeCount(), access.etag, server.ActiveMediaCopies())
	}
}

func waitForAudioValidator(t *testing.T) {
	t.Helper()
	stack := make([]byte, 64<<10)
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); runtime.Gosched() {
		length := runtime.Stack(stack, true)
		for goroutine := range strings.SplitSeq(string(stack[:length]), "\n\n") {
			if strings.Contains(goroutine, "[sync.Mutex.Lock]") && strings.Contains(goroutine, ".(*audioSourceAccess).open(") {
				return
			}
		}
	}
	t.Fatal("competing range never reached the audio validator lock")
}
