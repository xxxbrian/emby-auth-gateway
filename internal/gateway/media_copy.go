package gateway

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"
)

const (
	mediaCopyBufferSize      = 32 << 10
	mediaDirectionUpstream   = "upstream"
	mediaDirectionDownstream = "downstream"
)

// mediaCopyBufferPool recycles the fixed copy scratch. A buffer is owned by one
// copy at a time and returns to the pool only after the producer goroutine has
// joined, so the buffered path's private-base rule still holds.
var mediaCopyBufferPool = sync.Pool{New: func() any { return new([mediaCopyBufferSize]byte) }}

func acquireMediaCopyBuffer() *[mediaCopyBufferSize]byte {
	buffer, ok := mediaCopyBufferPool.Get().(*[mediaCopyBufferSize]byte)
	if !ok || buffer == nil {
		return new([mediaCopyBufferSize]byte)
	}
	return buffer
}

func releaseMediaCopyBuffer(buffer *[mediaCopyBufferSize]byte) {
	if buffer != nil {
		mediaCopyBufferPool.Put(buffer)
	}
}

var (
	errMediaLengthMismatch = errors.New("upstream media length mismatch")
	ErrInvalidMediaRead    = errors.New("invalid upstream media read")
	ErrInvalidMediaWrite   = errors.New("invalid downstream media write")
)

type mediaCopyOutcome string

const (
	mediaCopyOutcomeSuccess         mediaCopyOutcome = "success"
	mediaCopyOutcomeCanceled        mediaCopyOutcome = "canceled"
	mediaCopyOutcomeUpstreamError   mediaCopyOutcome = "upstream_error"
	mediaCopyOutcomeDownstreamError mediaCopyOutcome = "downstream_error"
	mediaCopyOutcomeShortWrite      mediaCopyOutcome = "short_write"
	mediaCopyOutcomeLengthMismatch  mediaCopyOutcome = "length_mismatch"
	mediaCopyOutcomeInvalidRead     mediaCopyOutcome = "invalid_read"
	mediaCopyOutcomeInvalidWrite    mediaCopyOutcome = "invalid_write"
	mediaCopyOutcomeNoProgress      mediaCopyOutcome = "no_progress"
	mediaCopyOutcomeInvariantError  mediaCopyOutcome = "invariant_error"
)

type mediaCopyResult struct {
	BytesRead         int64
	BytesWritten      int64
	Direction         string
	Duration          time.Duration
	Err               error
	PrimaryDirection  string
	PrimaryErr        error
	InvariantObserved bool
}

func copyMediaBody(dst io.Writer, src io.Reader, expectedLength int64) mediaCopyResult {
	started := time.Now()
	result := mediaCopyResult{}
	finish := func(direction string, err error) mediaCopyResult {
		result.Direction = direction
		result.Duration = time.Since(started)
		result.Err = err
		result.PrimaryDirection = direction
		result.PrimaryErr = err
		return result
	}

	buffer := acquireMediaCopyBuffer()
	defer releaseMediaCopyBuffer(buffer)
	emptyReads := 0
	for {
		n, readErr := src.Read(buffer[:])
		if n < 0 || n > len(buffer) {
			return finish(mediaDirectionUpstream, ErrInvalidMediaRead)
		}
		if n > 0 {
			emptyReads = 0
			result.BytesRead += int64(n)
			writeLength := n
			lengthMismatch := false
			if expectedLength >= 0 && result.BytesRead > expectedLength {
				writeLength = n - int(result.BytesRead-expectedLength)
				lengthMismatch = true
			}
			if writeLength > 0 {
				written, writeErr := dst.Write(buffer[:writeLength])
				if written < 0 || written > writeLength {
					return finish(mediaDirectionDownstream, ErrInvalidMediaWrite)
				}
				result.BytesWritten += int64(written)
				if writeErr != nil {
					return finish(mediaDirectionDownstream, writeErr)
				}
				if written < writeLength {
					return finish(mediaDirectionDownstream, io.ErrShortWrite)
				}
			}
			if lengthMismatch {
				return finish(mediaDirectionUpstream, errMediaLengthMismatch)
			}
		} else if readErr == nil {
			emptyReads++
			if emptyReads >= 100 {
				return finish(mediaDirectionUpstream, io.ErrNoProgress)
			}
		}

		if readErr == nil {
			continue
		}
		if readErr != io.EOF {
			return finish(mediaDirectionUpstream, readErr)
		}
		if expectedLength >= 0 && result.BytesRead < expectedLength {
			return finish(mediaDirectionUpstream, io.ErrUnexpectedEOF)
		}
		return finish("", nil)
	}
}

func classifyMediaCopyOutcome(result mediaCopyResult) mediaCopyOutcome {
	direction := result.PrimaryDirection
	err := result.PrimaryErr
	if direction == mediaDirectionDownstream {
		switch {
		case errors.Is(err, ErrInvalidMediaWrite):
			return mediaCopyOutcomeInvalidWrite
		case errors.Is(err, io.ErrShortWrite):
			return mediaCopyOutcomeShortWrite
		default:
			return mediaCopyOutcomeDownstreamError
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return mediaCopyOutcomeCanceled
	}
	if direction == mediaDirectionUpstream {
		switch {
		case errors.Is(err, errMediaLengthMismatch):
			return mediaCopyOutcomeLengthMismatch
		case errors.Is(err, ErrInvalidMediaRead):
			return mediaCopyOutcomeInvalidRead
		case errors.Is(err, io.ErrNoProgress):
			return mediaCopyOutcomeNoProgress
		default:
			return mediaCopyOutcomeUpstreamError
		}
	}
	if result.InvariantObserved {
		return mediaCopyOutcomeInvariantError
	}
	return mediaCopyOutcomeSuccess
}

func (s *Server) auditMediaCopyFailure(ex *proxyExchange, upstreamStatus int, result mediaCopyResult) {
	if result.Direction == mediaDirectionDownstream && !isTimeoutError(result.Err) {
		return
	}
	event := "proxy_media_upstream_failed"
	message := "upstream media stream failed"
	errorKind := "upstream_read_error"
	if result.Direction == mediaDirectionDownstream {
		event = "proxy_media_downstream_timeout"
		message = "downstream media stream timed out"
		errorKind = "downstream_timeout"
	} else if errors.Is(result.Err, io.ErrUnexpectedEOF) {
		errorKind = "upstream_unexpected_eof"
	} else if errors.Is(result.Err, errMediaLengthMismatch) {
		errorKind = "upstream_length_mismatch"
	}
	entry := ex.auditEntry(event, message, upstreamStatus)
	entry.ErrorKind = errorKind
	entry.Direction = result.Direction
	entry.BytesTransferred = result.BytesWritten
	entry.DurationMS = int(result.Duration.Milliseconds())
	entry.UpstreamStatus = upstreamStatus
	entry.ResponseCommitted = true
	s.audit(ex.r.Context(), entry)
}
