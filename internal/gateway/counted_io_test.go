package gateway

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
)

func TestCountedWriterRecordsEgressBeforeCopyCompletes(t *testing.T) {
	meter := telemetry.NewByteMeter()
	handle := meter.BeginTransfer(telemetry.TransferMeta{SessionID: "s", Method: "GET", MediaMode: "direct"})

	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte(strings.Repeat("x", 64*1024)))
		// leave pipe open briefly so "during stream" is observable
		time.Sleep(20 * time.Millisecond)
		_ = pw.Close()
	}()

	rec := httptest.NewRecorder()
	dst := newCountedWriter(rec, meter, handle)
	src := newCountedReader(pr, meter, handle)

	done := make(chan mediaCopyResult, 1)
	go func() {
		done <- copyMediaBody(dst, src, -1)
	}()

	// Poll until live egress is visible while copy may still be running.
	deadline := time.Now().Add(2 * time.Second)
	var out uint64
	for time.Now().Before(deadline) {
		_, out = meter.Totals()
		if out > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if out == 0 {
		t.Fatal("expected live egress > 0 before/during copy completion")
	}
	if meter.ActiveTransferCount() != 1 {
		t.Fatalf("active transfers=%d", meter.ActiveTransferCount())
	}

	result := <-done
	if result.Err != nil {
		t.Fatalf("copy: %v", result.Err)
	}
	handle.End(result.Err)
	if _, total := meter.Totals(); total < 64*1024 {
		t.Fatalf("total egress=%d", total)
	}
}

func TestCountedWriterNilMeterPassthrough(t *testing.T) {
	rec := httptest.NewRecorder()
	w := newCountedWriter(rec, nil, nil)
	n, err := w.Write([]byte("hello"))
	if err != nil || n != 5 {
		t.Fatalf("write n=%d err=%v", n, err)
	}
	if rec.Body.String() != "hello" {
		t.Fatalf("body=%q", rec.Body.String())
	}
	r := newCountedReader(bytes.NewReader([]byte("abc")), nil, nil)
	buf := make([]byte, 8)
	n, err = r.Read(buf)
	if err != nil && err != io.EOF {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("n=%d", n)
	}
}

func TestCountedIONilHandleLiveFallback(t *testing.T) {
	var read, written atomic.Int64
	w := newCountedWriterWithLive(httptest.NewRecorder(), nil, nil, &written)
	r := newCountedReaderWithLive(strings.NewReader("abc"), nil, nil, &read)
	if n, err := w.Write([]byte("hello")); err != nil || n != 5 {
		t.Fatalf("write n=%d err=%v", n, err)
	}
	buf := make([]byte, 8)
	if n, err := r.Read(buf); err != nil && err != io.EOF || n != 3 {
		t.Fatalf("read n=%d err=%v", n, err)
	}
	if read.Load() != 3 || written.Load() != 5 {
		t.Fatalf("fallback bytes=%d/%d", read.Load(), written.Load())
	}
}

func TestCountedIOInvalidAndShortWriteParity(t *testing.T) {
	meter := telemetry.NewByteMeter()
	handle := meter.BeginTransfer(telemetry.TransferMeta{SessionID: "parity"})
	invalidWrite := newCountedWriter(countedResultWriter{n: 4}, meter, handle)
	if n, _ := invalidWrite.Write([]byte("abc")); n != 4 {
		t.Fatalf("invalid write n=%d", n)
	}
	invalidRead := newCountedReader(countedResultReader{n: 4}, meter, handle)
	if n, _ := invalidRead.Read(make([]byte, 3)); n != 4 {
		t.Fatalf("invalid read n=%d", n)
	}
	if in, out := handle.Bytes(); in != 0 || out != 0 {
		t.Fatalf("invalid counts in=%d out=%d", in, out)
	}
	shortWrite := newCountedWriter(countedResultWriter{n: 2}, meter, handle)
	if n, _ := shortWrite.Write([]byte("abc")); n != 2 {
		t.Fatalf("short write n=%d", n)
	}
	if in, out := handle.Bytes(); in != 0 || out != 2 {
		t.Fatalf("short counts in=%d out=%d", in, out)
	}
}

func TestCountEgressWriteFailureIsReportedAndCountsNoBytes(t *testing.T) {
	meter := telemetry.NewByteMeter()
	writeErr := errors.New("write failed")
	w := &countedFailureWriter{err: writeErr}

	if _, err := countEgressWrite(w, meter, nil, []byte("payload")); !errors.Is(err, writeErr) {
		t.Fatalf("write error = %v, want %v", err, writeErr)
	}
	if in, out := meter.Totals(); in != 0 || out != 0 {
		t.Fatalf("failed write counted bytes in=%d out=%d", in, out)
	}
}

func TestCommittedProxyCopyFailure(t *testing.T) {
	t.Parallel()
	const gif = "GIF89afixture;"
	const rel = "/Items/fixture-token/Images/Primary"
	upstreamErr := errors.New("fixture sensitive upstream detail")
	for _, tc := range []struct {
		name, payload              string
		kind                       proxyResponseKind
		readErr                    error
		status, failWrite          int
		length                     int64
		short, canceled, anonymous bool
	}{
		{name: "ordinary upstream", readErr: upstreamErr},
		{name: "ordinary upstream canceled", readErr: errors.Join(upstreamErr, context.Canceled)},
		{name: "ordinary downstream", failWrite: 1},
		{name: "ordinary short write", short: true, failWrite: 1},
		{name: "ordinary client canceled", readErr: io.ErrUnexpectedEOF, canceled: true},
		{name: "image upstream", kind: proxyResponseImage, readErr: upstreamErr},
		{name: "image invalid", kind: proxyResponseImage, payload: "GIF89afixturex"},
		{name: "image downstream chunk", kind: proxyResponseImage, failWrite: 1},
		{name: "image downstream tail", kind: proxyResponseImage, failWrite: 2},
		{name: "image partial first write", kind: proxyResponseImage, status: http.StatusPartialContent, failWrite: 1},
		{name: "image canceled", kind: proxyResponseImage, readErr: io.ErrUnexpectedEOF, canceled: true},
		{name: "anonymous buffered downstream", anonymous: true, failWrite: 1},
		{name: "anonymous streamed downstream", anonymous: true, length: -1, failWrite: 1},
		{name: "anonymous streamed EOF canceled", anonymous: true, length: -1, canceled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewMemoryStore()
			meter := telemetry.NewByteMeter()
			server := NewServer(Config{Meter: meter}, store)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/emby"+rel, nil)
			if !tc.anonymous {
				req.AddCookie(&http.Cookie{Name: resourceCookieName, Value: "fixture-token"})
			}
			status, payload := cmp.Or(tc.status, http.StatusOK), cmp.Or(tc.payload, gif)
			reader := io.MultiReader(strings.NewReader(payload), proxyCopyEnd(func() error {
				if tc.canceled {
					cancel()
				}
				return cmp.Or(tc.readErr, io.EOF)
			}))
			length := cmp.Or(tc.length, int64(len(payload)))
			resp := &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"image/gif"}}, Body: io.NopCloser(reader), ContentLength: length}
			writer := &proxyCopyWriter{ResponseRecorder: &httptest.ResponseRecorder{Body: new(bytes.Buffer)}, failWrite: tc.failWrite, short: tc.short}
			ex := server.testExchange(writer, req, rel, nil)
			requireAbortHandler(t, func() {
				if tc.anonymous {
					server.writeAnonymousImageResponse(ex, resp)
					return
				}
				ex.session = testSession()
				server.writeProxyResponse(ex, resp, tc.kind)
			})
			if writer.Code != status {
				t.Errorf("committed status = %d, want %d", writer.Code, status)
			}
			// Failed bodies are audited once; the meter keeps only forwarded bytes.
			var want uint64
			if tc.readErr != nil && !tc.canceled || tc.payload != "" {
				want = 1
			}
			if audits := len(store.AuditLogs); audits != int(want) {
				t.Fatalf("audits = %d, want %d", audits, want)
			}
			if want != 0 && (store.AuditLogs[0].Event != "proxy_read_failed" || store.AuditLogs[0].Status != http.StatusBadGateway ||
				store.AuditLogs[0].Path != "/Items/[redacted]/Images/Primary" || store.AuditLogs[0].GatewayUserID != ex.session.GatewayUserID ||
				strings.Contains(store.AuditLogs[0].Message, "fixture sensitive upstream detail")) {
				t.Errorf("upstream audit = %#v", store.AuditLogs[0])
			}
		})
	}
}

type proxyCopyEnd func() error

func (end proxyCopyEnd) Read([]byte) (int, error) { return 0, end() }

type proxyCopyWriter struct {
	*httptest.ResponseRecorder
	failWrite, writes int
	short             bool
}

func (w *proxyCopyWriter) Write(data []byte) (int, error) {
	w.writes++
	if w.writes == w.failWrite {
		if w.short {
			return w.ResponseRecorder.Write(data[:len(data)-1])
		}
		return 0, errors.New("fixture downstream failure")
	}
	return w.ResponseRecorder.Write(data)
}

type countedFailureWriter struct {
	header http.Header
	err    error
}

type countedResultWriter struct{ n int }

func (countedResultWriter) Header() http.Header         { return make(http.Header) }
func (countedResultWriter) WriteHeader(int)             {}
func (w countedResultWriter) Write([]byte) (int, error) { return w.n, nil }

type countedResultReader struct{ n int }

func (r countedResultReader) Read([]byte) (int, error) { return r.n, nil }

func (w *countedFailureWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (*countedFailureWriter) WriteHeader(int) {}

func (w *countedFailureWriter) Write([]byte) (int, error) {
	return 0, w.err
}
