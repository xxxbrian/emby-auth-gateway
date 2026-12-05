package gateway

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// proxyCompressionFloor is the smallest buffered rewritten representation the
// gateway compresses. Below 1 KiB the gzip framing rarely pays for itself.
const proxyCompressionFloor = 1024

// encodeRewrittenRepresentation returns the bytes, encoding, and size-based
// negotiability of a buffered rewritten body. Partial and unsatisfied-range
// representations stay identity: a range describes one representation, and
// re-encoding it would mislabel the slice. Media copies, images, and upstream
// framing never reach this encoder.
func encodeRewrittenRepresentation(r *http.Request, status int, body []byte) ([]byte, bool, bool) {
	if len(body) < proxyCompressionFloor || status == http.StatusPartialContent || status == http.StatusRequestedRangeNotSatisfiable {
		return body, false, false
	}
	if !acceptsGzipCoding(r.Header) {
		return body, false, true
	}
	return gzipCompressPooled(body), true, true
}

var gzipWriterPool = sync.Pool{
	New: func() any {
		writer, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return writer
	},
}

func gzipCompressPooled(data []byte) []byte {
	writer := gzipWriterPool.Get().(*gzip.Writer)
	var compressed bytes.Buffer
	writer.Reset(&compressed)
	// Writes into a bytes.Buffer cannot fail, so neither can the final Close;
	// a reset writer is reusable even if its previous close failed.
	_, _ = writer.Write(data)
	_ = writer.Close()
	// Detach the response buffer before releasing the writer: the pool keeps
	// the compressor workspace for reuse, not the per-response allocation.
	writer.Reset(io.Discard)
	gzipWriterPool.Put(writer)
	return compressed.Bytes()
}

// acceptsGzipCoding reports whether the client accepts gzip at all, applying
// the RFC 9110 accept-encoding rules: a coding listed with any non-zero
// weight is acceptable, an explicit entry wins over the wildcard, and a zero
// weight rejects the coding. There is no cross-coding preference comparison:
// the server may send any acceptable representation. x-gzip is the
// historical alias of gzip (RFC 9110 §8.4.3).
func acceptsGzipCoding(h http.Header) bool {
	gzipQ, xGzipQ, wildcardQ := -1, -1, -1
	for _, value := range h.Values("Accept-Encoding") {
		for part := range strings.SplitSeq(value, ",") {
			coding, q := splitCodingEntry(part)
			switch strings.ToLower(coding) {
			case "gzip":
				gzipQ = max(gzipQ, q)
			case "x-gzip":
				xGzipQ = max(xGzipQ, q)
			case "*":
				wildcardQ = max(wildcardQ, q)
			}
		}
	}
	// The emitted token is gzip, so its explicit weight rules first. The
	// x-gzip alias applies only when gzip itself is absent; the wildcard is
	// the fallback for both.
	if gzipQ >= 0 {
		return gzipQ > 0
	}
	if xGzipQ >= 0 {
		return xGzipQ > 0
	}
	return wildcardQ > 0
}

// splitCodingEntry parses one accept-encoding entry into its coding token and
// weight in thousandths. Only a leading q parameter carries the weight
// (RFC 9110 §12.4.2); a malformed qvalue rejects the entry with weight zero.
func splitCodingEntry(part string) (string, int) {
	coding, params, _ := strings.Cut(part, ";")
	firstParam, _, _ := strings.Cut(params, ";")
	weight := 1000
	name, value, _ := strings.Cut(strings.TrimSpace(firstParam), "=")
	if name != "" && strings.EqualFold(name, "q") {
		if parsed, valid := parseQValueThousandths(strings.TrimSpace(value)); valid {
			weight = parsed
		} else {
			weight = 0
		}
	}
	return strings.TrimSpace(coding), weight
}

func parseQValueThousandths(value string) (int, bool) {
	var whole, digits string
	switch parts := strings.Split(value, "."); len(parts) {
	case 1:
		whole = parts[0]
	case 2:
		whole, digits = parts[0], parts[1]
	default:
		return 0, false
	}
	switch {
	case whole == "0":
	case whole == "1" && strings.Trim(digits, "0") == "":
		return 1000, len(digits) <= 3
	default:
		return 0, false
	}
	if len(digits) > 3 {
		return 0, false
	}
	weight := 0
	for _, digit := range digits {
		if digit < '0' || digit > '9' {
			return 0, false
		}
		weight = weight*10 + int(digit-'0')
	}
	for i := len(digits); i < 3; i++ {
		weight *= 10
	}
	return weight, true
}

// writeRewrittenRepresentation commits the upstream headers, merges
// Accept-Encoding into Vary, and writes the buffered rewritten body as gzip
// or identity with the exact representation length. The body is already in
// memory, so the Content-Length always describes what is sent.
func (s *Server) writeRewrittenRepresentation(ex *proxyExchange, resp *http.Response, body []byte, commit func()) {
	w := ex.w
	out, compressed, negotiable := encodeRewrittenRepresentation(ex.r, resp.StatusCode, body)
	commit()
	if negotiable {
		mergeVaryTokens(w.Header(), "Accept-Encoding")
	}
	if compressed {
		w.Header().Set("Content-Encoding", "gzip")
		// Content-Encoding suppresses net/http's type sniffing, so preserve
		// the type the identity variant would have inferred for an untyped
		// upstream body: both variants carry one Content-Type.
		if _, hasContentType := w.Header()["Content-Type"]; !hasContentType {
			w.Header().Set("Content-Type", http.DetectContentType(body))
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(resp.StatusCode)
	_, _ = countEgressWrite(w, s.meter, nil, out)
}
