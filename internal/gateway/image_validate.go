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
		if err != nil && err != io.EOF {
			s.abortProxyBody(r, rel, session, err)
		}
		if err != io.EOF {
			s.copyProxyBodyOrAbort(w, r, rel, resp.Body, session)
		}
		return
	}

	dst := newCountedWriter(w, s.meter, nil)
	validator := newImageStreamValidator(dst, resp.Header.Get("Content-Type"))
	if _, writeErr := validator.Write(first[:n]); writeErr != nil {
		s.abortProxyBody(r, rel, session, writeErr)
	}
	if err != nil && err != io.EOF {
		s.abortProxyBody(r, rel, session, err)
	}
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

type imageStreamValidator struct {
	dst         io.Writer
	mediaType   string
	prefix      []byte
	tail        []byte
	total       int64
	passthrough bool
}

func newImageStreamValidator(dst io.Writer, contentType string) *imageStreamValidator {
	mediaType, _, _ := mime.ParseMediaType(contentType)
	return &imageStreamValidator{dst: dst, mediaType: mediaType, passthrough: mediaType != "image/jpeg" && mediaType != "image/png" && mediaType != "image/webp"}
}

func (v *imageStreamValidator) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	v.total += int64(len(p))
	if len(v.prefix) < imageValidationTailSize {
		need := imageValidationTailSize - len(v.prefix)
		if need > len(p) {
			need = len(p)
		}
		v.prefix = append(v.prefix, p[:need]...)
	}
	if v.passthrough {
		return v.dst.Write(p)
	}

	combined := make([]byte, 0, len(v.tail)+len(p))
	combined = append(combined, v.tail...)
	combined = append(combined, p...)
	if len(combined) <= imageValidationTailSize {
		v.tail = combined
		return len(p), nil
	}
	flushLen := len(combined) - imageValidationTailSize
	if _, err := v.dst.Write(combined[:flushLen]); err != nil {
		return 0, err
	}
	v.tail = append(v.tail[:0], combined[flushLen:]...)
	return len(p), nil
}

func (v *imageStreamValidator) Finish() error {
	if v.passthrough {
		return nil
	}
	if err := v.validate(); err != nil {
		return err
	}
	_, err := v.dst.Write(v.tail)
	return err
}

func (v *imageStreamValidator) validate() error {
	switch v.mediaType {
	case "image/jpeg":
		if len(v.prefix) < 2 || len(v.tail) < 2 || v.prefix[0] != 0xff || v.prefix[1] != 0xd8 || v.tail[len(v.tail)-2] != 0xff || v.tail[len(v.tail)-1] != 0xd9 {
			return errors.New("backend returned an incomplete JPEG image")
		}
	case "image/png":
		pngSignature := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
		pngIEND := []byte{0, 0, 0, 0, 'I', 'E', 'N', 'D', 0xae, 0x42, 0x60, 0x82}
		if len(v.prefix) < len(pngSignature) || !bytes.Equal(v.prefix[:len(pngSignature)], pngSignature) || len(v.tail) != len(pngIEND) || !bytes.Equal(v.tail, pngIEND) {
			return errors.New("backend returned an incomplete PNG image")
		}
	case "image/webp":
		if len(v.prefix) < 12 || string(v.prefix[:4]) != "RIFF" || string(v.prefix[8:12]) != "WEBP" || int64(binary.LittleEndian.Uint32(v.prefix[4:8]))+8 != v.total {
			return errors.New("backend returned an incomplete WebP image")
		}
	}
	return nil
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
