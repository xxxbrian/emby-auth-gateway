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

const (
	imageValidationTailSize = 12
	jpegImageSignature      = "\xff\xd8"
	pngImageSignature       = "\x89PNG\r\n\x1a\n"
)

var errInvalidImageBody = errors.New("backend returned an invalid or incomplete image")

func imageSignatureMatches(mediaType string, prefix []byte) bool {
	switch mediaType {
	case "image/jpeg":
		return bytes.HasPrefix(prefix, []byte(jpegImageSignature))
	case "image/png":
		return bytes.HasPrefix(prefix, []byte(pngImageSignature))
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
	jpeg           jpegImageFraming
	png            pngImageFraming
}

func newImageStreamValidator(dst io.Writer, contentType string, expectedLength int64) *imageStreamValidator {
	mediaType, _, _ := mime.ParseMediaType(contentType)
	validator := &imageStreamValidator{dst: dst, mediaType: mediaType, expectedLength: expectedLength}
	switch mediaType {
	case "image/jpeg":
		validator.jpeg.skip = len(jpegImageSignature)
	case "image/png":
		validator.png.skip = int64(len(pngImageSignature))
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
	switch v.mediaType {
	case "image/jpeg":
		if !v.jpeg.consume(chunk) {
			return 0, errInvalidImageBody
		}
	case "image/png":
		if !v.png.consume(chunk) {
			return 0, errInvalidImageBody
		}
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
	case "image/jpeg":
		valid = valid && v.jpeg.done
	case "image/png":
		valid = valid && v.png.done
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

type jpegFramingState uint8

const (
	jpegMarkerStart jpegFramingState = iota
	jpegMarkerCode
	jpegLengthHigh
	jpegLengthLow
)

type jpegImageFraming struct {
	skip       int
	state      jpegFramingState
	lengthHigh byte
	scanning   bool
	done       bool
}

func (framing *jpegImageFraming) consume(chunk []byte) bool {
	for len(chunk) > 0 && !framing.done {
		if framing.skip > 0 {
			count := min(framing.skip, len(chunk))
			framing.skip -= count
			chunk = chunk[count:]
			continue
		}
		switch framing.state {
		case jpegMarkerStart:
			marker := 0
			if framing.scanning {
				marker = bytes.IndexByte(chunk, 0xff)
				if marker < 0 {
					return true
				}
			} else if chunk[0] != 0xff {
				return false
			}
			chunk = chunk[marker+1:]
			framing.state = jpegMarkerCode
		case jpegMarkerCode:
			marker := chunk[0]
			chunk = chunk[1:]
			switch {
			case marker == 0xff:
				continue
			case marker == 0xd9:
				framing.done = true
			case marker == 0xd8 || (marker == 0 && !framing.scanning):
				return false
			case marker == 0 || (marker >= 0xd0 && marker <= 0xd7):
				framing.state = jpegMarkerStart
			case marker == 0x01:
				framing.scanning = false
				framing.state = jpegMarkerStart
			default:
				framing.scanning = marker == 0xda
				framing.state = jpegLengthHigh
			}
		case jpegLengthHigh:
			framing.lengthHigh = chunk[0]
			chunk = chunk[1:]
			framing.state = jpegLengthLow
		case jpegLengthLow:
			length := int(framing.lengthHigh)<<8 | int(chunk[0])
			if length < 2 {
				return false
			}
			framing.skip = length - 2
			chunk = chunk[1:]
			framing.state = jpegMarkerStart
		}
	}
	return true
}

type pngImageFraming struct {
	skip       int64
	header     [12]byte
	headerSize int
	done       bool
}

func (framing *pngImageFraming) consume(chunk []byte) bool {
	for len(chunk) > 0 && !framing.done {
		if framing.skip > 0 {
			count := min(framing.skip, int64(len(chunk)))
			framing.skip -= count
			chunk = chunk[count:]
			continue
		}
		target := 8
		if framing.headerSize >= target {
			target = len(framing.header)
		}
		count := copy(framing.header[framing.headerSize:target], chunk)
		framing.headerSize += count
		chunk = chunk[count:]
		if framing.headerSize < target {
			break
		}
		if target == len(framing.header) {
			framing.done = binary.BigEndian.Uint32(framing.header[8:]) == 0xae426082
			return framing.done
		}
		length := binary.BigEndian.Uint32(framing.header[:4])
		if length > 0x7fffffff {
			return false
		}
		if string(framing.header[4:8]) == "IEND" {
			if length != 0 {
				return false
			}
			continue
		}
		framing.skip = int64(length) + 4
		framing.headerSize = 0
	}
	return true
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
