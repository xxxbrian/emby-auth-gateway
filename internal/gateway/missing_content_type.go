package gateway

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/http"
	"time"
)

const missingContentTypeSniffSize = 512

func (s *Server) writeMissingContentTypeResponse(w http.ResponseWriter, r *http.Request, rel string, resp *http.Response, session *Session, upstream upstreamRequestSnapshot, gatewayToken, publicGatewayBase string) {
	started := time.Now()
	body, decoder, err := proxyBodyReader(resp)
	if err != nil {
		s.writeProxyReadFailure(w, r, rel, session, err, started, resp.StatusCode)
		return
	}
	if decoder != nil {
		defer decoder.Close()
	}
	reader, jsonCandidate, err := sniffMissingContentType(body)
	if err != nil {
		s.writeProxyReadFailure(w, r, rel, session, err, started, resp.StatusCode)
		return
	}
	if jsonCandidate {
		data, readErr := readLimited(reader, proxyJSONLimit)
		if readErr != nil {
			s.writeProxyReadFailure(w, r, rel, session, readErr, started, resp.StatusCode)
			return
		}
		if s.tryWriteProxyJSON(w, r, rel, resp, session, upstream, gatewayToken, publicGatewayBase, data, started) {
			return
		}
		reader = bufio.NewReader(bytes.NewReader(data))
	}

	s.clearMediaWriteDeadlineNow(w, r, rel, resp, session)
	kind, expectedLength := proxyResponseMedia, resp.ContentLength
	if decoder != nil {
		kind, expectedLength = proxyResponseRewrittenBytes, -1
	}
	commitProxyResponseHeaders(w.Header(), r, resp, kind, rel, session, upstream, gatewayToken, publicGatewayBase, s.cfg.GatewayServerID)
	setContentLength(w.Header(), expectedLength)
	w.WriteHeader(resp.StatusCode)
	s.copyMediaReaderOrAbort(w, r, rel, reader, expectedLength, resp.StatusCode, session)
}

func sniffMissingContentType(body io.Reader) (*bufio.Reader, bool, error) {
	reader := bufio.NewReaderSize(body, missingContentTypeSniffSize)
	for index := 1; index <= missingContentTypeSniffSize; index++ {
		data, err := reader.Peek(index)
		if len(data) >= index {
			switch data[index-1] {
			case ' ', '\t', '\r', '\n':
				// Keep looking for a JSON container marker.
			case '{', '[':
				return reader, true, nil
			default:
				return reader, false, nil
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return reader, false, nil
			}
			return reader, false, err
		}
	}
	return reader, false, nil
}
