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

func (s *Server) writeMissingContentTypeResponse(ex *proxyExchange, resp *http.Response) {
	w := ex.w
	started := time.Now()
	body, decoder, err := proxyBodyReader(resp)
	if err != nil {
		s.writeProxyReadFailure(ex, err, started, resp.StatusCode)
		return
	}
	if decoder != nil {
		defer decoder.Close()
	}
	reader, jsonCandidate, err := sniffMissingContentType(body)
	if err != nil {
		s.writeProxyReadFailure(ex, err, started, resp.StatusCode)
		return
	}
	if jsonCandidate {
		data, readErr := readLimited(reader, proxyJSONLimit)
		if readErr != nil {
			s.writeProxyReadFailure(ex, readErr, started, resp.StatusCode)
			return
		}
		if s.tryWriteProxyJSON(ex, resp, data, started) {
			return
		}
		reader = bufio.NewReader(bytes.NewReader(data))
	}

	s.clearMediaWriteDeadlineNow(ex, resp)
	kind, expectedLength := proxyResponseMedia, resp.ContentLength
	if decoder != nil {
		kind, expectedLength = proxyResponseRewrittenBytes, -1
	}
	commitProxyResponseHeaders(ex, resp, kind)
	setContentLength(w.Header(), expectedLength)
	w.WriteHeader(resp.StatusCode)
	s.copyMediaReaderOrAbort(ex, reader, expectedLength, resp.StatusCode)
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
