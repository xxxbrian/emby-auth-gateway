package telemetry

import (
	"container/heap"
	"time"
)

// Each active record owns one heap entry. Renewals update it in place, even
// when reports arrive out of order. All operations run under Registry.mu.
type expiryEntry struct {
	key      string
	lastSeen *time.Time
	index    int
}

type expiryQueue []*expiryEntry

func (q expiryQueue) Len() int           { return len(q) }
func (q expiryQueue) Less(i, j int) bool { return q[i].lastSeen.Before(*q[j].lastSeen) }

func (q expiryQueue) Swap(i, j int) {
	q[i], q[j] = q[j], q[i]
	q[i].index = i
	q[j].index = j
}

func (q *expiryQueue) Push(value any) {
	entry := value.(*expiryEntry)
	entry.index = len(*q)
	*q = append(*q, entry)
}

func (q *expiryQueue) Pop() any {
	last := len(*q) - 1
	entry := (*q)[last]
	(*q)[last] = nil
	*q = (*q)[:last]
	return entry
}

func (q *expiryQueue) touch(entry *expiryEntry, key string, lastSeen *time.Time, at time.Time) {
	*lastSeen = at
	if entry.lastSeen == nil {
		entry.key = key
		entry.lastSeen = lastSeen
		heap.Push(q, entry)
		return
	}
	heap.Fix(q, entry.index)
}

func expireBefore[T any](q *expiryQueue, records map[string]*T, cutoff time.Time) {
	for len(*q) > 0 && (*q)[0].lastSeen.Before(cutoff) {
		entry := heap.Pop(q).(*expiryEntry)
		delete(records, entry.key)
	}
}
