package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"golang.org/x/image/webp"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
)

func TestAnonymousItemImageForwardsOnlyValidatedTokenlessRequest(t *testing.T) {
	const namespace = "namespace-1"
	var imageCalls int
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/System/Info/Public":
			writeTestJSON(w, map[string]any{"Id": namespace})
		case "/emby/Items/person/Images/Primary/0", "/emby/Items/person/Images/Primary":
			imageCalls++
			if r.Method == http.MethodGet && r.URL.RawQuery != "width=100&sig=a%2Bb" {
				t.Fatalf("anonymous GET query = %q", r.URL.RawQuery)
			}
			if r.Header.Get("Cookie") != "" || r.Header.Get("X-Emby-Token") != "" || r.Header.Get("Authorization") != "" || r.UserAgent() != "SenPlayer/6.1.3" {
				t.Fatalf("anonymous request query/cookie/token/auth/ua = %q/%q/%q/%q/%q", r.URL.RawQuery, r.Header.Get("Cookie"), r.Header.Get("X-Emby-Token"), r.Header.Get("Authorization"), r.UserAgent())
			}
			auth := r.Header.Get("X-Emby-Authorization")
			if auth == "" || strings.Contains(auth, "UserId=") || strings.Contains(auth, "Token=") || (r.Method == http.MethodGet && (r.Header.Get("Range") != "bytes=0-" || r.Header.Get("If-None-Match") != `"etag"`)) {
				t.Fatalf("anonymous identity/range = %q/%q/%q", auth, r.Header.Get("Range"), r.Header.Get("If-None-Match"))
			}
			w.Header().Set("Content-Type", "image/gif")
			w.Header().Set("ETag", `"etag"`)
			w.Header().Set("Set-Cookie", "backend=secret")
			w.Header().Set("Content-Range", "bytes 0-13/14")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(anonymousGIF())
		default:
			t.Fatalf("unexpected backend path %q", r.URL.Path)
		}
	}))
	defer backend.Close()
	server := anonymousImageGateway(t, backend.URL+"/emby", namespace)
	gw := httptest.NewServer(server)
	defer gw.Close()
	req := mustRequest(t, http.MethodGet, gw.URL+"/emby/Items/person/Images/Primary/0?width=100&sig=a%2Bb", nil)
	req.Header.Set("Cookie", "other=keep")
	req.Header.Set("Range", "bytes=0-")
	req.Header.Set("If-None-Match", `"etag"`)
	resp := do(t, req)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || string(body) != string(anonymousGIF()) || resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Set-Cookie") != "" || resp.Header.Get("ETag") != `"etag"` || imageCalls != 1 {
		t.Fatalf("anonymous image status/body/headers/calls = %d/%q/%#v/%d", resp.StatusCode, body, resp.Header, imageCalls)
	}

	head := do(t, mustRequest(t, http.MethodHead, gw.URL+"/emby/Items/person/Images/Primary", nil))
	headBody, _ := io.ReadAll(head.Body)
	_ = head.Body.Close()
	if head.StatusCode != http.StatusPartialContent || len(headBody) != 0 || head.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("HEAD status/body/cache = %d/%q/%q", head.StatusCode, headBody, head.Header.Get("Cache-Control"))
	}
}

func TestAnonymousItemImagePrecedenceAndAvailability(t *testing.T) {
	const namespace = "namespace-1"
	var calls int
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/emby/System/Info/Public" {
			writeTestJSON(w, map[string]any{"Id": namespace})
			return
		}
		calls++
		w.Header().Set("Content-Type", "image/gif")
		_, _ = w.Write(anonymousGIF())
	}))
	defer backend.Close()
	configured := anonymousImageGateway(t, backend.URL+"/emby", namespace)
	gw := httptest.NewServer(configured)
	defer gw.Close()
	for _, tc := range []struct {
		name  string
		apply func(*http.Request)
	}{
		{"invalid query", func(r *http.Request) { r.URL.RawQuery = "api_key=invalid" }},
		{"empty query", func(r *http.Request) { r.URL.RawQuery = "api_key=" }},
		{"empty generic query", func(r *http.Request) { r.URL.RawQuery = "token=" }},
		{"invalid header", func(r *http.Request) { r.Header.Set("X-Emby-Token", "invalid") }},
		{"empty header", func(r *http.Request) { r.Header.Set("X-Emby-Token", "") }},
		{"empty media header", func(r *http.Request) { r.Header.Set("X-MediaBrowser-Token", "") }},
		{"empty emby authorization", func(r *http.Request) { r.Header.Set("X-Emby-Authorization", "") }},
		{"empty authorization", func(r *http.Request) { r.Header.Set("Authorization", "") }},
		{"malformed authorization", func(r *http.Request) { r.Header.Set("Authorization", "not emby") }},
		{"empty reserved cookie", func(r *http.Request) { r.Header.Set("Cookie", resourceCookieName+"=") }},
		{"duplicate reserved cookie", func(r *http.Request) { r.Header.Set("Cookie", resourceCookieName+"=one; "+resourceCookieName+"=two") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := mustRequest(t, http.MethodGet, gw.URL+"/emby/Items/item/Images/Primary", nil)
			tc.apply(req)
			resp := do(t, req)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("Cache-Control") != "private, no-store" {
				t.Fatalf("status/cache = %d/%q", resp.StatusCode, resp.Header.Get("Cache-Control"))
			}
		})
	}
	if calls != 0 {
		t.Fatalf("credentialed requests reached anonymous upstream: %d", calls)
	}

	unavailable := NewServer(Config{}, anonymousImageTestStore(backend.URL+"/emby", namespace))
	unavailableGW := httptest.NewServer(unavailable)
	defer unavailableGW.Close()
	resp := do(t, mustRequest(t, http.MethodGet, unavailableGW.URL+"/emby/Items/item/Images/Primary", nil))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Cache-Control") != "no-store" || calls != 0 {
		t.Fatalf("unavailable status/cache/calls = %d/%q/%d", resp.StatusCode, resp.Header.Get("Cache-Control"), calls)
	}

	absent := httptest.NewServer(NewServer(Config{}, NewMemoryStore()))
	defer absent.Close()
	resp = do(t, mustRequest(t, http.MethodGet, absent.URL+"/emby/Items/item/Images/Primary", nil))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("absent singleton status/cache = %d/%q", resp.StatusCode, resp.Header.Get("Cache-Control"))
	}
}

func TestAnonymousItemImageScopeAndFailures(t *testing.T) {
	const namespace = "namespace-1"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/emby/System/Info/Public" {
			writeTestJSON(w, map[string]any{"Id": namespace})
			return
		}
		switch r.URL.Query().Get("mode") {
		case "notfound":
			w.WriteHeader(http.StatusNotFound)
		case "bad":
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("ETag", `"backend-etag"`)
			_, _ = w.Write([]byte("backend secret"))
		default:
			w.Header().Set("Content-Type", "image/gif")
			_, _ = w.Write(anonymousGIF())
		}
	}))
	defer backend.Close()
	gw := httptest.NewServer(anonymousImageGateway(t, backend.URL+"/emby", namespace))
	defer gw.Close()
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/Items/item/Images/Primary?mode=notfound", http.StatusNotFound},
		{"/Items/item/Images/Primary?mode=bad", http.StatusBadGateway},
		{"/Items/item/Images/Primary?UserId=other", http.StatusBadRequest},
		{"/Users/user/Images/Primary", http.StatusUnauthorized},
		{"/Items/item/Images/Primary/abc", http.StatusUnauthorized},
	} {
		resp := do(t, mustRequest(t, http.MethodGet, gw.URL+"/emby"+tc.path, nil))
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		wantCache := "no-store"
		if strings.HasPrefix(tc.path, "/Users/") {
			wantCache = "private, no-store"
		}
		if strings.HasSuffix(tc.path, "/abc") {
			wantCache = ""
		}
		if resp.StatusCode != tc.want || resp.Header.Get("Cache-Control") != wantCache || strings.Contains(string(body), "backend secret") || (strings.Contains(tc.path, "mode=bad") && resp.Header.Get("ETag") != "") {
			t.Fatalf("%s status/cache/body = %d/%q/%q", tc.path, resp.StatusCode, resp.Header.Get("Cache-Control"), body)
		}
	}
}

func TestAnonymousItemImageOneBytePartialJPEG(t *testing.T) {
	const namespace = "namespace-1"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/emby/System/Info/Public" {
			writeTestJSON(w, map[string]any{"Id": namespace})
			return
		}
		if r.Header.Get("Range") != "bytes=0-0" || r.Header.Get("If-Range") != `"etag"` {
			t.Fatalf("range validators = %q/%q", r.Header.Get("Range"), r.Header.Get("If-Range"))
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Content-Range", "bytes 0-0/4")
		w.Header().Set("ETag", `"etag"`)
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte{0xff})
	}))
	defer backend.Close()
	gw := httptest.NewServer(anonymousImageGateway(t, backend.URL+"/emby", namespace))
	defer gw.Close()
	req := mustRequest(t, http.MethodGet, gw.URL+"/emby/Items/item/Images/Primary", nil)
	req.Header.Set("Range", "bytes=0-0")
	req.Header.Set("If-Range", `"etag"`)
	resp := do(t, req)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || len(body) != 1 || body[0] != 0xff || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("one-byte partial = %d/%x/%#v", resp.StatusCode, body, resp.Header)
	}
}

func TestImageStreamValidatorChecksFraming(t *testing.T) {
	png := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte{0, 0, 0, 0, 'I', 'E', 'N', 'D', 0xae, 0x42, 0x60, 0x82}...)
	webp := []byte{'R', 'I', 'F', 'F', 4, 0, 0, 0, 'W', 'E', 'B', 'P'}
	for _, tc := range []struct {
		contentType string
		body        []byte
	}{
		{"image/jpeg", []byte{0xff, 0xd8, 0xff, 0xd9}},
		{"image/png", png},
		{"image/webp", webp},
		{"image/gif", anonymousGIF()},
	} {
		if !imageStreamAccepts(tc.body, tc.contentType) || imageStreamAccepts(tc.body[:len(tc.body)-1], tc.contentType) || imageStreamAccepts([]byte("not an image"), tc.contentType) {
			t.Fatalf("format validation failed for %s", tc.contentType)
		}
	}
	validRange := func(value string, contentLength int64) bool {
		_, ok := anonymousContentRangeLength(value, contentLength)
		return ok
	}
	if !validRange("bytes 0-0/4", 1) || validRange("bytes 1-0/4", 1) || validRange("bytes 0-1/4", 1) {
		t.Fatal("Content-Range validation mismatch")
	}
}

func TestImageStreamValidatorAcceptsJPEGAndPNGWithTrailingPadding(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.Set(0, 0, color.RGBA{R: 0xff, A: 0xff})
	var jpegBody, pngBody bytes.Buffer
	if err := jpeg.Encode(&jpegBody, img, nil); err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(&pngBody, img); err != nil {
		t.Fatal(err)
	}
	if !imageStreamAccepts(append(jpegBody.Bytes(), 0, 0), "image/jpeg") || !imageStreamAccepts(append(pngBody.Bytes(), 0, 0), "image/png") {
		t.Fatal("stdlib image fixture rejected")
	}
}

func imageStreamAccepts(body []byte, contentType string) bool {
	var written bytes.Buffer
	validator := newImageStreamValidator(&written, contentType, int64(len(body)))
	_, err := io.Copy(validator, iotest.OneByteReader(bytes.NewReader(body)))
	return err == nil && validator.Finish() == nil && bytes.Equal(written.Bytes(), body)
}

func TestAnonymousPartialImageAbortsOnTruncationOrReadError(t *testing.T) {
	for _, body := range []io.Reader{strings.NewReader("x"), errorAfterReader{Reader: strings.NewReader("x"), err: errors.New("upstream failed")}} {
		server := NewServer(Config{}, NewMemoryStore())
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://gateway/emby/Items/item/Images/Primary", nil)
		resp := &http.Response{StatusCode: http.StatusPartialContent, Header: http.Header{"Content-Type": []string{"image/jpeg"}, "Content-Range": []string{"bytes 0-1/4"}}, Body: io.NopCloser(body), ContentLength: -1}
		func() {
			defer func() {
				if recovered := recover(); recovered != http.ErrAbortHandler {
					t.Fatalf("recover = %#v, want ErrAbortHandler", recovered)
				}
			}()
			server.writeAnonymousPartialImage(server.newProxyExchange(recorder, req, resolveRoute(req, "/Items/item/Images/Primary", "")), resp)
		}()
	}
}

type errorAfterReader struct {
	io.Reader
	err error
}

func (r errorAfterReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF && n == 0 {
		return 0, r.err
	}
	return n, err
}

func TestAnonymousItemImage304AndAdmissionTimeout(t *testing.T) {
	const namespace = "namespace-1"
	var imageCalls atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/emby/System/Info/Public" {
			writeTestJSON(w, map[string]any{"Id": namespace})
			return
		}
		imageCalls.Add(1)
		w.Header().Set("ETag", `"etag"`)
		w.WriteHeader(http.StatusNotModified)
	}))
	defer backend.Close()
	server := anonymousImageGateway(t, backend.URL+"/emby", namespace)
	gw := httptest.NewServer(server)
	defer gw.Close()
	resp := do(t, mustRequest(t, http.MethodGet, gw.URL+"/emby/Items/item/Images/Primary", nil))
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotModified || len(body) != 0 || resp.Header.Get("ETag") != `"etag"` || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("304 response = %d/%q/%#v", resp.StatusCode, body, resp.Header)
	}
	for range cap(server.anonymousImageSlots) {
		server.anonymousImageSlots <- struct{}{}
	}
	resp = do(t, mustRequest(t, http.MethodGet, gw.URL+"/emby/Items/item/Images/Primary", nil))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Cache-Control") != "no-store" || imageCalls.Load() != 1 {
		t.Fatalf("admission timeout status/cache/upstream calls = %d/%q/%d", resp.StatusCode, resp.Header.Get("Cache-Control"), imageCalls.Load())
	}
}

func TestAnonymousImageBodylessResponsesDoNotReadUpstream(t *testing.T) {
	server := NewServer(Config{}, NewMemoryStore())
	cases := []struct {
		method string
		resp   *http.Response
		want   int
	}{
		{http.MethodHead, &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"image/gif"}, "Content-Length": []string{"14"}}, Body: panicReadCloser{}}, http.StatusOK},
		{http.MethodGet, &http.Response{StatusCode: http.StatusNotModified, Header: http.Header{"ETag": []string{`"etag"`}}, Body: panicReadCloser{}}, http.StatusNotModified},
		{http.MethodHead, &http.Response{StatusCode: http.StatusPartialContent, Header: http.Header{"Content-Type": []string{"image/jpeg"}, "Content-Range": []string{"bytes 0-0/4"}}, Body: panicReadCloser{}, ContentLength: 1}, http.StatusPartialContent},
	}
	for _, tc := range cases {
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, "http://gateway/emby/Items/item/Images/Primary", nil)
		server.writeAnonymousImageResponse(server.newProxyExchange(recorder, req, resolveRoute(req, "/Items/item/Images/Primary", "")), tc.resp)
		if recorder.Code != tc.want || recorder.Header().Get("Cache-Control") != "no-store" || recorder.Body.Len() != 0 {
			t.Fatalf("%s status/cache/body = %d/%q/%q", tc.method, recorder.Code, recorder.Header().Get("Cache-Control"), recorder.Body.Bytes())
		}
	}
}

func TestAnonymousItemImageQueuesBeforeUpstreamAndHonorsCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		emitter := observe.NewEmitter(8)
		defer emitter.Close()
		var imageCalls atomic.Int32
		server := anonymousImageTransportGateway(t, 0, func(r *http.Request) (*http.Response, error) {
			imageCalls.Add(1)
			return &http.Response{
				StatusCode:    http.StatusOK,
				Header:        http.Header{"Content-Type": []string{"image/gif"}},
				ContentLength: int64(len(anonymousGIF())),
				Body:          io.NopCloser(bytes.NewReader(anonymousGIF())),
			}, nil
		})
		server.emitter = emitter
		for range cap(server.anonymousImageSlots) {
			server.anonymousImageSlots <- struct{}{}
		}
		const target = "/emby/Items/item/Images/Primary"
		queued := httptest.NewRecorder()
		queuedDone := make(chan struct{})
		go func() {
			defer close(queuedDone)
			server.ServeHTTP(queued, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
		}()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		canceled := httptest.NewRecorder()
		canceledDone := make(chan any, 1)
		go func() {
			canceledDone <- serveAnonymousImageAndRecover(server, canceled, ctx, http.MethodHead)
		}()
		synctest.Wait()
		if got := imageCalls.Load(); got != 0 {
			t.Fatalf("queued requests made %d upstream calls", got)
		}
		cancel()
		synctest.Wait()
		select {
		case aborted := <-canceledDone:
			requireCanceledAnonymousImage(t, aborted, canceled, emitter)
		default:
			t.Fatal("canceled request is still waiting")
		}
		<-server.anonymousImageSlots
		<-queuedDone
		if queued.Code != http.StatusOK || !bytes.Equal(queued.Body.Bytes(), anonymousGIF()) || imageCalls.Load() != 1 {
			t.Fatalf("resumed request status/body/calls = %d/%x/%d", queued.Code, queued.Body.Bytes(), imageCalls.Load())
		}
	})
}

func serveAnonymousImageAndRecover(server *Server, recorder *httptest.ResponseRecorder, ctx context.Context, method string) (aborted any) {
	defer func() { aborted = recover() }()
	server.ServeHTTP(recorder, httptest.NewRequestWithContext(ctx, method, "/emby/Items/item/Images/Primary", nil))
	return nil
}

func requireCanceledAnonymousImage(t *testing.T, aborted any, recorder *httptest.ResponseRecorder, emitter *observe.Emitter) {
	t.Helper()
	requests := eventsOf(drainEvents(emitter), observe.KindRequest)
	if aborted != http.ErrAbortHandler || len(recorder.Header()) != 0 || recorder.Body.Len() != 0 {
		t.Fatalf("cancel panic/header count/body length = %v/%d/%d", aborted, len(recorder.Header()), recorder.Body.Len())
	}
	if len(requests) != 1 || requests[0].StatusClass != observe.Status0 || requests[0].Outcome != observe.OutcomeCanceled {
		t.Fatalf("canceled request events = %+v", requests)
	}
}

type waitingAnonymousImageReader struct {
	ctx    context.Context
	prefix []byte
}

func (reader *waitingAnonymousImageReader) Read(buffer []byte) (int, error) {
	if len(reader.prefix) != 0 {
		count := copy(buffer, reader.prefix)
		reader.prefix = reader.prefix[count:]
		return count, nil
	}
	<-reader.ctx.Done()
	return 0, reader.ctx.Err()
}

func TestAnonymousImageReadIdleTimeoutClosesBodyAndReleasesAdmission(t *testing.T) {
	fixture := anonymousGIF()
	for _, tc := range []struct {
		name            string
		status          int
		length          int64
		prefix          []byte
		wantStatus      int
		wantAbort       bool
		wantStatusClass string
	}{
		{"buffered probe", http.StatusOK, int64(len(fixture)), fixture[:1], http.StatusGatewayTimeout, false, observe.Status5xx},
		{"stream copy", http.StatusOK, -1, fixture[:12], http.StatusOK, true, observe.Status0},
		{"range probe", http.StatusPartialContent, 2, nil, http.StatusGatewayTimeout, false, observe.Status5xx},
		{"range copy", http.StatusPartialContent, 2, fixture[:1], http.StatusPartialContent, true, observe.Status0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				emitter := observe.NewEmitter(8)
				defer emitter.Close()
				body := &lifecycleCloseBody{}
				server := anonymousImageTransportGateway(t, 0, func(req *http.Request) (*http.Response, error) {
					body.Reader = &waitingAnonymousImageReader{ctx: req.Context(), prefix: tc.prefix}
					resp := lifecycleResponse(tc.status, "image/gif", body)
					resp.ContentLength = tc.length
					if tc.status == http.StatusPartialContent {
						resp.Header.Set("Content-Range", "bytes 0-1/14")
					}
					return resp, nil
				})
				server.emitter = emitter
				recorder := httptest.NewRecorder()
				done := make(chan any, 1)
				go func() { done <- serveAnonymousImageAndRecover(server, recorder, ctx, http.MethodGet) }()
				synctest.Wait()
				time.Sleep(proxyResponseHeaderTimeout - time.Nanosecond)
				synctest.Wait()
				if len(server.anonymousImageSlots) != 1 || body.closeCount() != 0 {
					t.Fatal("read ended before the idle deadline")
				}
				time.Sleep(2 * time.Nanosecond)
				synctest.Wait()
				select {
				case aborted := <-done:
					if (tc.wantAbort && aborted != http.ErrAbortHandler) || (!tc.wantAbort && aborted != nil) {
						t.Fatalf("idle timeout panic = %v", aborted)
					}
				default:
					t.Fatal("idle read did not finish")
				}
				if recorder.Code != tc.wantStatus || recorder.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("idle timeout status/cache = %d/%q", recorder.Code, recorder.Header().Get("Cache-Control"))
				}
				requests := eventsOf(drainEvents(emitter), observe.KindRequest)
				if len(requests) != 1 || requests[0].StatusClass != tc.wantStatusClass || requests[0].Outcome != observe.OutcomeError {
					t.Fatalf("idle timeout request events = %+v", requests)
				}
				if ctx.Err() != nil || len(server.anonymousImageSlots) != 0 || body.closeCount() != 1 {
					t.Fatalf("client context error/active slots/body closes = %v/%d/%d", ctx.Err(), len(server.anonymousImageSlots), body.closeCount())
				}
			})
		})
	}
}

func TestAnonymousImageClientCancellationBeforeHeaders(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		wantCloses int32
	}{
		{"upstream response", 0, 0},
		{"full image probe", http.StatusOK, 1},
		{"range probe", http.StatusPartialContent, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				emitter := observe.NewEmitter(8)
				defer emitter.Close()
				body := &lifecycleCloseBody{}
				server := anonymousImageTransportGateway(t, 0, func(req *http.Request) (*http.Response, error) {
					if tc.status == 0 {
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					body.Reader = &waitingAnonymousImageReader{ctx: req.Context()}
					resp := lifecycleResponse(tc.status, "image/gif", body)
					if tc.status == http.StatusPartialContent {
						resp.Header.Set("Content-Range", "bytes 0-1/14")
					}
					return resp, nil
				})
				server.emitter = emitter
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				recorder := httptest.NewRecorder()
				done := make(chan any, 1)
				go func() { done <- serveAnonymousImageAndRecover(server, recorder, ctx, http.MethodGet) }()
				synctest.Wait()
				cancel()
				requireCanceledAnonymousImage(t, <-done, recorder, emitter)
				if len(server.anonymousImageSlots) != 0 || body.closeCount() != tc.wantCloses {
					t.Fatalf("active slots/body closes after cancel = %d/%d", len(server.anonymousImageSlots), body.closeCount())
				}
			})
		})
	}
}

func TestAnonymousItemImageStreamsBeforeEOFWithoutClientTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var data bytes.Buffer
		if err := jpeg.Encode(&data, image.NewRGBA(image.Rect(0, 0, 2, 2)), nil); err != nil {
			t.Fatal(err)
		}
		reader, writer := io.Pipe()
		defer writer.Close()
		defer reader.Close()
		var upstreamContext context.Context
		server := anonymousImageTransportGateway(t, time.Second, func(r *http.Request) (*http.Response, error) {
			upstreamContext = r.Context()
			return &http.Response{
				StatusCode:    http.StatusOK,
				Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
				ContentLength: -1,
				Body:          reader,
			}, nil
		})
		recorder := httptest.NewRecorder()
		done := make(chan struct{})
		var aborted any
		go func() {
			defer close(done)
			defer func() { aborted = recover() }()
			server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/emby/Items/item/Images/Primary", nil))
		}()
		imageBody := data.Bytes()
		trailer := len(imageBody) - 2
		if _, err := writer.Write(imageBody[:trailer]); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		_, upstreamHasDeadline := upstreamContext.Deadline()
		if recorder.Body.Len() == 0 || upstreamHasDeadline {
			t.Errorf("before EOF body bytes/whole-request deadline = %d/%v", recorder.Body.Len(), upstreamHasDeadline)
		}
		delay := proxyResponseHeaderTimeout/2 + time.Second
		for offset := trailer; offset < len(imageBody); offset++ {
			time.Sleep(delay)
			if err := upstreamContext.Err(); err != nil {
				t.Fatalf("progressing upstream request ended: %v", err)
			}
			if _, err := writer.Write(imageBody[offset : offset+1]); err != nil {
				t.Fatal(err)
			}
		}
		_ = writer.Close()
		<-done
		if aborted != nil || recorder.Code != http.StatusOK || !bytes.Equal(recorder.Body.Bytes(), imageBody) || recorder.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("stream aborted/status/body bytes/cache = %v/%d/%d/%q", aborted, recorder.Code, recorder.Body.Len(), recorder.Header().Get("Cache-Control"))
		}
	})
}

func TestAnonymousItemImageAbortsIncompleteStreamAndReleasesAdmission(t *testing.T) {
	var fixture bytes.Buffer
	if err := jpeg.Encode(&fixture, image.NewRGBA(image.Rect(0, 0, 2, 2)), nil); err != nil {
		t.Fatal(err)
	}
	body := fixture.Bytes()[:fixture.Len()-2]
	server := anonymousImageTransportGateway(t, 0, func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
			ContentLength: -1,
			Body:          io.NopCloser(bytes.NewReader(body)),
		}, nil
	})
	recorder := httptest.NewRecorder()
	requireAbortHandler(t, func() {
		server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/emby/Items/item/Images/Primary", nil))
	})
	if recorder.Code != http.StatusOK || recorder.Body.Len() >= len(body) || recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("aborted stream status/body bytes/cache = %d/%d/%q", recorder.Code, recorder.Body.Len(), recorder.Header().Get("Cache-Control"))
	}
	if slots := len(server.anonymousImageSlots); slots != 0 {
		t.Fatalf("active anonymous image slots after abort = %d, want 0", slots)
	}
}

func TestAnonymousFullImagePrivateCacheRequiresValidation(t *testing.T) {
	var fixture bytes.Buffer
	if err := gif.Encode(&fixture, image.NewPaletted(image.Rect(0, 0, 1, 1), color.Palette{color.Black}), nil); err != nil {
		t.Fatal(err)
	}
	body := fixture.Bytes()
	for _, tc := range []struct {
		name, upstreamCache, wantCache string
		declaredLength                 int64
		wantStatus                     int
	}{
		{"valid image", "public, max-age=3600", "private, max-age=60, must-revalidate", int64(len(body)), http.StatusOK},
		{"origin no-store", "no-store", "no-store", int64(len(body)), http.StatusOK},
		{"origin no-cache", "no-cache", "no-store", int64(len(body)), http.StatusOK},
		{"incomplete body", "", "no-store", int64(len(body) + 1), http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := anonymousImageTransportGateway(t, 0, func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        http.Header{"Content-Type": []string{"image/gif"}, "Cache-Control": []string{tc.upstreamCache}},
					ContentLength: tc.declaredLength,
					Body:          io.NopCloser(bytes.NewReader(body)),
				}, nil
			})
			recorder := httptest.NewRecorder()
			server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/emby/Items/item/Images/Primary", nil))
			resp := recorder.Result()
			defer resp.Body.Close()
			if resp.StatusCode != tc.wantStatus || resp.Header.Get("Cache-Control") != tc.wantCache {
				t.Fatalf("status/cache = %d/%q, want %d/%q", resp.StatusCode, resp.Header.Get("Cache-Control"), tc.wantStatus, tc.wantCache)
			}
			if resp.StatusCode == http.StatusOK && (!bytes.Equal(recorder.Body.Bytes(), body) || resp.ContentLength != int64(len(body))) {
				t.Fatalf("image body/length = %x/%d", recorder.Body.Bytes(), resp.ContentLength)
			}
			if strings.HasPrefix(tc.wantCache, "private") {
				for _, name := range []string{"Accept", "Cookie", "Authorization", "X-Emby-Authorization", "X-Emby-Token", "X-MediaBrowser-Token"} {
					if !headerHasToken(resp.Header, "Vary", name) {
						t.Errorf("Vary = %q, missing %s", resp.Header.Get("Vary"), name)
					}
				}
			}
		})
	}
}

func TestAnonymousJPEGAndPNGRequireCompleteTopLevelFraming(t *testing.T) {
	imageFixture := image.NewRGBA(image.Rect(0, 0, 1, 1))
	var jpegBody, pngBody bytes.Buffer
	if err := jpeg.Encode(&jpegBody, imageFixture, nil); err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(&pngBody, imageFixture); err != nil {
		t.Fatal(err)
	}
	jpegPreview := binary.BigEndian.AppendUint16([]byte{0xff, 0xe1}, uint16(jpegBody.Len()+2))
	jpegPreview = append(jpegPreview, jpegBody.Bytes()...)
	jpegWithPreview := bytes.Join([][]byte{jpegBody.Bytes()[:2], jpegPreview, jpegBody.Bytes()[2:]}, nil)
	pngPreviewData := append([]byte("prVw"), pngBody.Bytes()...)
	pngPreview := binary.BigEndian.AppendUint32(nil, uint32(pngBody.Len()))
	pngPreview = append(pngPreview, pngPreviewData...)
	pngPreview = binary.BigEndian.AppendUint32(pngPreview, crc32.ChecksumIEEE(pngPreviewData))
	pngTrailer := pngBody.Len() - 12
	pngWithPreview := bytes.Join([][]byte{pngBody.Bytes()[:pngTrailer], pngPreview, pngBody.Bytes()[pngTrailer:]}, nil)

	for _, format := range []struct {
		contentType string
		body        []byte
		trailerSize int
	}{
		{"image/jpeg", jpegWithPreview, 2},
		{"image/png", pngWithPreview, 12},
	} {
		t.Run(format.contentType, func(t *testing.T) {
			complete := append(bytes.Clone(format.body), 0, 0)
			incomplete := format.body[:len(format.body)-format.trailerSize]
			for _, tc := range []struct {
				name       string
				body       []byte
				streamed   bool
				wantStatus int
				wantCache  string
			}{
				{"complete with padding", complete, false, http.StatusOK, "private, max-age=60, must-revalidate"},
				{"incomplete buffered", incomplete, false, http.StatusBadGateway, "no-store"},
				{"incomplete streamed", incomplete, true, http.StatusOK, "no-store"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					server := anonymousImageTransportGateway(t, 0, func(*http.Request) (*http.Response, error) {
						resp := lifecycleResponse(http.StatusOK, format.contentType, io.NopCloser(iotest.OneByteReader(bytes.NewReader(tc.body))))
						if !tc.streamed {
							resp.ContentLength = int64(len(tc.body))
						}
						return resp, nil
					})
					recorder := httptest.NewRecorder()
					aborted := serveAnonymousImageAndRecover(server, recorder, t.Context(), http.MethodGet)
					if (tc.streamed && aborted != http.ErrAbortHandler) || (!tc.streamed && aborted != nil) {
						t.Fatalf("image response panic = %v", aborted)
					}
					if recorder.Code != tc.wantStatus || recorder.Header().Get("Cache-Control") != tc.wantCache {
						t.Fatalf("image status/cache = %d/%q, want %d/%q", recorder.Code, recorder.Header().Get("Cache-Control"), tc.wantStatus, tc.wantCache)
					}
					if !tc.streamed && tc.wantStatus == http.StatusOK && !bytes.Equal(recorder.Body.Bytes(), tc.body) {
						t.Fatal("complete image body changed")
					}
				})
			}
		})
	}
}

func anonymousImageTransportGateway(t *testing.T, timeout time.Duration, imageTransport roundTripFunc) *Server {
	t.Helper()
	const namespace = "namespace-1"
	client := &http.Client{Timeout: timeout, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/emby/System/Info/Public" {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"Id":"namespace-1"}`))}, nil
		}
		return imageTransport(r)
	})}
	server := NewServer(Config{HTTPClient: client}, anonymousImageTestStore("http://origin.test/emby", namespace))
	if err := server.ValidateAnonymousImageNamespace(t.Context()); err != nil {
		t.Fatal(err)
	}
	return server
}

func TestAnonymousItemImageRedirectIsContained(t *testing.T) {
	const namespace = "namespace-1"
	var targetCalls int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { targetCalls++ }))
	defer target.Close()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/emby/System/Info/Public" {
			writeTestJSON(w, map[string]any{"Id": namespace})
			return
		}
		w.Header().Set("Location", target.URL+"/next?api_key=backend-token")
		w.Header().Set("Set-Cookie", "backend=secret")
		w.WriteHeader(http.StatusFound)
	}))
	defer backend.Close()
	gw := httptest.NewServer(anonymousImageGateway(t, backend.URL+"/emby", namespace))
	defer gw.Close()
	resp := do(t, mustRequest(t, http.MethodGet, gw.URL+"/emby/Items/item/Images/Primary", nil))
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway || resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Location") != "" || resp.Header.Get("Set-Cookie") != "" || strings.Contains(string(body), backend.URL) || strings.Contains(string(body), "backend-token") || targetCalls != 0 {
		t.Fatalf("redirect response leaked or followed: %d/%#v/%q target=%d", resp.StatusCode, resp.Header, body, targetCalls)
	}
}

func TestAnonymousItemImageUsesOnlySelectedIngress(t *testing.T) {
	const namespace = "namespace-1"
	selectedMode := "notfound"
	var selectedCalls, otherCalls int
	selected := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/emby/System/Info/Public" {
			writeTestJSON(w, map[string]any{"Id": namespace})
			return
		}
		selectedCalls++
		if selectedMode == "notfound" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/emby/System/Info/Public" {
			writeTestJSON(w, map[string]any{"Id": namespace})
			return
		}
		otherCalls++
		w.Header().Set("Content-Type", "image/gif")
		_, _ = w.Write(anonymousGIF())
	}))
	defer selected.Close()
	defer other.Close()
	store := anonymousImageTestStore(selected.URL+"/emby", namespace)
	store.UpstreamEndpoints["inactive"] = domain.UpstreamEndpoint{ID: "inactive", SourceID: "source", Key: "secondary", BaseURL: other.URL + "/emby", Enabled: false}
	server := NewServer(Config{}, store)
	if err := server.ValidateAnonymousImageNamespace(context.Background()); err != nil {
		t.Fatal(err)
	}
	gw := httptest.NewServer(server)
	defer gw.Close()
	for _, want := range []int{http.StatusNotFound, http.StatusInternalServerError} {
		resp := do(t, mustRequest(t, http.MethodGet, gw.URL+"/emby/Items/item/Images/Primary", nil))
		_ = resp.Body.Close()
		if resp.StatusCode != want || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("selected status/cache = %d/%q", resp.StatusCode, resp.Header.Get("Cache-Control"))
		}
		selectedMode = "failure"
	}
	selected.Close()
	resp := do(t, mustRequest(t, http.MethodGet, gw.URL+"/emby/Items/item/Images/Primary", nil))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway || resp.Header.Get("Cache-Control") != "no-store" || selectedCalls != 2 || otherCalls != 0 {
		t.Fatalf("selected/no-retry calls = %d/%d status=%d", selectedCalls, otherCalls, resp.StatusCode)
	}
}

func TestAnonymousItemImageHTTPNamespaceMutationAndRecovery(t *testing.T) {
	const namespace = "namespace-1"
	var imageCalls int
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/emby/System/Info/Public" {
			writeTestJSON(w, map[string]any{"Id": namespace})
			return
		}
		imageCalls++
		w.Header().Set("Content-Type", "image/gif")
		_, _ = w.Write(anonymousGIF())
	}))
	defer backend.Close()
	store := anonymousImageTestStore(backend.URL+"/emby", namespace)
	server := NewServer(Config{}, store)
	if err := server.ValidateAnonymousImageNamespace(context.Background()); err != nil {
		t.Fatal(err)
	}
	gw := httptest.NewServer(server)
	defer gw.Close()
	store.mu.Lock()
	endpoint := store.UpstreamEndpoints["endpoint"]
	endpoint.BaseURL = backend.URL + "/changed"
	store.UpstreamEndpoints["endpoint"] = endpoint
	store.mu.Unlock()
	resp := do(t, mustRequest(t, http.MethodGet, gw.URL+"/emby/Items/item/Images/Primary", nil))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Cache-Control") != "no-store" || imageCalls != 0 {
		t.Fatalf("mutated status/calls = %d/%d", resp.StatusCode, imageCalls)
	}
	store.mu.Lock()
	endpoint.BaseURL = backend.URL + "/emby"
	store.UpstreamEndpoints["endpoint"] = endpoint
	store.mu.Unlock()
	if err := server.ValidateAnonymousImageNamespace(context.Background()); err != nil {
		t.Fatal(err)
	}
	resp = do(t, mustRequest(t, http.MethodGet, gw.URL+"/emby/Items/item/Images/Primary", nil))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || imageCalls != 1 {
		t.Fatalf("recovery status/calls = %d/%d", resp.StatusCode, imageCalls)
	}
}

func TestAnonymousPartialImageAbortsOnExcessLength(t *testing.T) {
	server := NewServer(Config{}, NewMemoryStore())
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://gateway/emby/Items/item/Images/Primary", nil)
	resp := &http.Response{StatusCode: http.StatusPartialContent, Header: http.Header{"Content-Type": []string{"image/jpeg"}, "Content-Range": []string{"bytes 0-0/4"}}, Body: io.NopCloser(strings.NewReader("xx")), ContentLength: -1}
	defer func() {
		if recovered := recover(); recovered != http.ErrAbortHandler {
			t.Fatalf("recover = %#v", recovered)
		}
	}()
	server.writeAnonymousPartialImage(server.newProxyExchange(recorder, req, resolveRoute(req, "/Items/item/Images/Primary", "")), resp)
}

func TestImageStreamValidatorAcceptsStdlibGIFAndMinimalWebP(t *testing.T) {
	img := image.NewPaletted(image.Rect(0, 0, 1, 1), color.Palette{color.Black, color.White})
	img.SetColorIndex(0, 0, 1)
	var gifBody bytes.Buffer
	if err := gif.Encode(&gifBody, img, nil); err != nil {
		t.Fatal(err)
	}
	if !imageStreamAccepts(gifBody.Bytes(), "image/gif") {
		t.Fatal("stdlib GIF rejected")
	}
	// Go's standard library does not encode/decode WebP. This compact known 1x1
	// WebP fixture avoids adding a decoder dependency just for this regression.
	webpBody, err := base64.StdEncoding.DecodeString("UklGRiQAAABXRUJQVlA4IBgAAAAwAQCdASoBAAEAAgA0JaQAA3AA/vuUAAA=")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := webp.Decode(bytes.NewReader(webpBody)); err != nil {
		t.Fatalf("known WebP fixture did not decode: %v", err)
	}
	if !imageStreamAccepts(webpBody, "image/webp") {
		t.Fatal("minimal WebP framing rejected")
	}
}

func anonymousImageGateway(t *testing.T, baseURL, namespace string) *Server {
	t.Helper()
	store := anonymousImageTestStore(baseURL, namespace)
	server := NewServer(Config{}, store)
	if err := server.ValidateAnonymousImageNamespace(context.Background()); err != nil {
		t.Fatal(err)
	}
	return server
}

func anonymousGIF() []byte { return []byte("GIF89a\x00\x00\x00\x00\x00\x00\x00;") }

func TestAnonymousPartialImageBypassesMediaGateAndTransfers(t *testing.T) {
	meter := telemetry.NewByteMeter()
	server := NewServer(Config{Meter: meter}, NewMemoryStore())
	pr, pw := io.Pipe()
	resp := &http.Response{StatusCode: http.StatusPartialContent, Header: http.Header{"Content-Type": []string{"image/jpeg"}, "Content-Range": []string{"bytes 0-3/10"}}, Body: pr, ContentLength: 4}
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://gateway/emby/Items/item/Images/Primary", nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.writeAnonymousPartialImage(server.newProxyExchange(recorder, req, resolveRoute(req, "/Items/item/Images/Primary", "")), resp)
	}()
	// The first byte is the pre-header probe; the second is read by the body
	// copy, so once both writes return the range is mid-stream.
	for i := 0; i < 2; i++ {
		if _, err := pw.Write([]byte{0xff}); err != nil {
			t.Fatal(err)
		}
	}
	if n := server.ActiveMediaCopies(); n != 0 {
		t.Fatalf("active media copies = %d, want 0", n)
	}
	release, err := server.TryAcquireReconfigure(context.Background(), false)
	if err != nil {
		t.Fatalf("non-force reconfigure blocked by an image range: %v", err)
	}
	release(false)
	if transfers := meter.ActiveTransfers(); len(transfers) != 0 {
		t.Fatalf("image range opened a media transfer: %#v", transfers)
	}
	if _, err := pw.Write([]byte{0xd8, 0xff}); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()
	<-done
	if recorder.Code != http.StatusPartialContent || recorder.Body.Len() != 4 {
		t.Fatalf("status/body = %d/%d", recorder.Code, recorder.Body.Len())
	}
	if ingress, egress := meter.Totals(); ingress != 4 || egress != 4 {
		t.Fatalf("bandwidth ingress/egress = %d/%d, want 4/4", ingress, egress)
	}
}
