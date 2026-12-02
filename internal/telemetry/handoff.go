package telemetry

import "sync/atomic"

// Handoff is a bounded, non-blocking queue that hands final records from the
// request path to a single background consumer (the history recorder).
// Push never blocks: when the queue is full the record is dropped and
// counted, so a slow or absent consumer can never delay a request.
type Handoff[T any] struct {
	ch    chan T
	drops atomic.Uint64
}

// NewHandoff creates a queue holding at most capacity records.
func NewHandoff[T any](capacity int) *Handoff[T] {
	if capacity <= 0 {
		capacity = 1
	}
	return &Handoff[T]{ch: make(chan T, capacity)}
}

// Push enqueues v without blocking and reports whether it was kept.
func (q *Handoff[T]) Push(v T) bool {
	if q == nil {
		return false
	}
	select {
	case q.ch <- v:
		return true
	default:
		q.drops.Add(1)
		return false
	}
}

// Drain removes up to limit queued records, oldest first. A non-positive
// limit drains at most the queue capacity.
func (q *Handoff[T]) Drain(limit int) []T {
	if q == nil {
		return nil
	}
	if limit <= 0 || limit > cap(q.ch) {
		limit = cap(q.ch)
	}
	var out []T
	for len(out) < limit {
		select {
		case v := <-q.ch:
			out = append(out, v)
		default:
			return out
		}
	}
	return out
}

// Drops returns how many records were dropped because the queue was full.
func (q *Handoff[T]) Drops() uint64 {
	if q == nil {
		return 0
	}
	return q.drops.Load()
}
