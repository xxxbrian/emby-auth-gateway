package gateway

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
)

func (s *Server) writeImageProxyResponse(w http.ResponseWriter, r *http.Request, rel string, resp *http.Response, session *Session) {
	var first [imageValidationTailSize]byte
	readStarted := time.Now()
	n, err := resp.Body.Read(first[:])
	if err != nil && err != io.EOF {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Del("ETag")
		w.Header().Del("Last-Modified")
		s.handlePreHeaderProxyFailure(w, r, rel, session, err, proxyFailureDetails{Event: "proxy_invalid_image", AuditMessage: "backend image response read failed", ClientBody: "invalid image response", FallbackKind: "upstream_read_error", Duration: time.Since(readStarted), UpstreamStatus: resp.StatusCode})
		return
	}
	if n == 0 {
		if err == io.EOF {
			s.rejectInvalidImageResponse(w, r, rel, session, "backend returned an empty image")
			return
		}
		s.rejectInvalidImageResponse(w, r, rel, session, "backend returned an invalid image response")
		return
	}
	if s.meter != nil && n > 0 {
		s.meter.AddIngress(int64(n))
	}

	setContentLength(w.Header(), resp.ContentLength)
	w.WriteHeader(resp.StatusCode)
	fullImage := resp.StatusCode == http.StatusOK && strings.TrimSpace(r.Header.Get("Range")) == "" && strings.TrimSpace(resp.Header.Get("Content-Range")) == ""
	if !fullImage {
		if _, writeErr := countEgressWrite(w, s.meter, nil, first[:n]); writeErr != nil {
			return
		}
		if err != io.EOF {
			s.copyProxyBodyOrAbort(w, r, rel, resp.Body, session)
		}
		return
	}

	dst := newCountedWriter(w, s.meter, nil)
	validator := newImageStreamValidator(dst, resp.Header.Get("Content-Type"), resp.ContentLength)
	if _, writeErr := validator.Write(first[:n]); writeErr != nil {
		s.abortProxyBody(r, rel, session, writeErr)
	}
	// A read error other than EOF already returned above.
	if err != io.EOF {
		src := newCountedReader(resp.Body, s.meter, nil)
		if _, copyErr := io.Copy(validator, src); copyErr != nil {
			s.abortProxyBody(r, rel, session, copyErr)
		}
	}
	if finishErr := validator.Finish(); finishErr != nil {
		s.abortProxyBody(r, rel, session, finishErr)
	}
}

const imageValidationTailSize = 12

var errInvalidImageBody = errors.New("backend returned an invalid or incomplete image")

func imageSignatureMatches(mediaType string, prefix []byte) bool {
	switch mediaType {
	case "image/jpeg":
		return bytes.HasPrefix(prefix, []byte("\xff\xd8"))
	case "image/png":
		return bytes.HasPrefix(prefix, []byte("\x89PNG\r\n\x1a\n"))
	case "image/webp":
		return len(prefix) >= 12 && string(prefix[:4]) == "RIFF" && string(prefix[8:12]) == "WEBP"
	case "image/gif":
		return bytes.HasPrefix(prefix, []byte("GIF87a")) || bytes.HasPrefix(prefix, []byte("GIF89a"))
	}
	return false
}

type imageStreamValidator struct {
	dst            io.Writer
	mediaType      string
	expectedLength int64
	total          int64
	prefix         [imageValidationTailSize]byte
	tail           [imageValidationTailSize]byte
	terminator     string
	sawTerminator  bool
}

func newImageStreamValidator(dst io.Writer, contentType string, expectedLength int64) *imageStreamValidator {
	mediaType, _, _ := mime.ParseMediaType(contentType)
	validator := &imageStreamValidator{dst: dst, mediaType: mediaType, expectedLength: expectedLength}
	switch mediaType {
	case "image/jpeg":
		validator.terminator = "\xff\xd9"
	case "image/png":
		validator.terminator = "\x00\x00\x00\x00IEND\xae\x42\x60\x82"
	case "image/webp", "image/gif":
	default:
		validator.mediaType = ""
	}
	return validator
}

func (v *imageStreamValidator) Write(chunk []byte) (int, error) {
	if v.mediaType == "" {
		return v.dst.Write(chunk)
	}
	buffered := int(min(v.total, imageValidationTailSize))
	copy(v.prefix[buffered:], chunk)
	v.total += int64(len(chunk))
	if v.expectedLength >= 0 && v.total > v.expectedLength {
		return 0, errInvalidImageBody
	}
	if v.terminator != "" && !v.sawTerminator {
		v.sawTerminator = containsImageTerminator(v.terminator, v.tail[:buffered], chunk)
	}

	flush := max(0, buffered+len(chunk)-imageValidationTailSize)
	flushTail := min(flush, buffered)
	if _, err := v.writeChunk(v.tail[:flushTail]); err != nil {
		return 0, err
	}
	flushChunk := flush - flushTail
	if n, err := v.writeChunk(chunk[:flushChunk]); err != nil {
		return n, err
	}
	remaining := copy(v.tail[:], v.tail[flushTail:buffered])
	copy(v.tail[remaining:], chunk[flushChunk:])
	return len(chunk), nil
}

func containsImageTerminator(terminator string, tail, chunk []byte) bool {
	var seam [2 * (imageValidationTailSize - 1)]byte
	overlap := min(len(tail), len(terminator)-1)
	n := copy(seam[:], tail[len(tail)-overlap:])
	n += copy(seam[n:], chunk[:min(len(chunk), len(terminator)-1)])
	return bytes.Contains(chunk, []byte(terminator)) || bytes.Contains(seam[:n], []byte(terminator))
}

func (v *imageStreamValidator) writeChunk(chunk []byte) (int, error) {
	if len(chunk) == 0 {
		return 0, nil
	}
	n, err := v.dst.Write(chunk)
	if err == nil && n != len(chunk) {
		err = io.ErrShortWrite
	}
	return n, err
}

func (v *imageStreamValidator) Finish() error {
	if v.mediaType == "" {
		return nil
	}
	if v.expectedLength >= 0 && v.total != v.expectedLength {
		return io.ErrUnexpectedEOF
	}
	buffered := min(v.total, imageValidationTailSize)
	valid := imageSignatureMatches(v.mediaType, v.prefix[:buffered])
	switch v.mediaType {
	case "image/jpeg", "image/png":
		valid = valid && v.sawTerminator
	case "image/webp":
		valid = valid && int64(binary.LittleEndian.Uint32(v.prefix[4:8]))+8 == v.total
	case "image/gif":
		valid = valid && v.total >= 14 && v.tail[imageValidationTailSize-1] == ';'
	}
	if !valid {
		return errInvalidImageBody
	}
	_, err := v.writeChunk(v.tail[:buffered])
	return err
}

func (s *Server) rejectInvalidImageResponse(w http.ResponseWriter, r *http.Request, rel string, session *Session, message string) {
	if resourceRouteFromContext(r) == resourceRouteImage {
		w.Header().Set("Cache-Control", "private, no-store")
		mergeVaryCookie(w.Header())
	} else {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.Header().Del("ETag")
	w.Header().Del("Last-Modified")
	s.audit(r.Context(), AuditLog{GatewayUserID: sessionGatewayUserID(session), SyntheticUserID: sessionSyntheticUserID(session), Event: "proxy_invalid_image", Message: message, RemoteIP: s.clientIP(r), Method: r.Method, Path: rel, Status: http.StatusBadGateway})
	http.Error(w, "invalid image response", http.StatusBadGateway)
}
