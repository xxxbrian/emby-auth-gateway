package pbstore

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"
	"github.com/xxxbrian/emby-auth-gateway/internal/gateway"
)

const (
	auditQueueCapacity = 50
	auditFlushInterval = 250 * time.Millisecond
	auditWriteTimeout  = time.Second
)

type auditQueue struct {
	mu        sync.Mutex
	pending   []queuedAudit
	anonymous map[auditKey]int
	rejected  uint64
	closed    bool
	stop      chan struct{}
	done      chan struct{}
	cancel    context.CancelFunc

	write  func(context.Context, []gateway.AuditLog) error
	report func(rejected, failed uint64)
}

type auditKey struct {
	event, ip, path string
}

type queuedAudit struct {
	entry gateway.AuditLog
	count uint64
}

// RecordAudit hands a gateway audit event to the background writer.
func (s *Store) RecordAudit(_ context.Context, entry gateway.AuditLog) error {
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = time.Now().UTC()
	}
	s.audits.enqueue(entry)
	return nil
}

// CloseAudits stops admission and drains the gateway audit queue until ctx expires.
func (s *Store) CloseAudits(ctx context.Context) {
	s.audits.close(ctx)
}

func (q *auditQueue) enqueue(entry gateway.AuditLog) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		q.rejected++
		return
	}

	key := auditKey{event: entry.Event, ip: entry.RemoteIP, path: entry.Path}
	anonymous := entry.GatewayUserID == "" && entry.SyntheticUserID == ""
	if index, found := q.anonymous[key]; anonymous && found {
		q.pending[index].count++
		return
	}
	if len(q.pending) >= auditQueueCapacity {
		q.rejected++
		return
	}
	if anonymous {
		if q.anonymous == nil {
			q.anonymous = make(map[auditKey]int)
		}
		q.anonymous[key] = len(q.pending)
	}
	q.pending = append(q.pending, queuedAudit{entry: entry, count: 1})
	if q.done == nil {
		ctx, cancel := context.WithCancel(context.Background())
		q.cancel, q.stop, q.done = cancel, make(chan struct{}), make(chan struct{})
		go q.run(ctx)
	}
}

func (q *auditQueue) run(ctx context.Context) {
	defer close(q.done)
	defer q.cancel()
	ticker := time.NewTicker(auditFlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-q.stop:
			q.flush(ctx)
			return
		case <-ticker.C:
			q.flush(ctx)
		}
	}
}

func (q *auditQueue) flush(ctx context.Context) {
	q.mu.Lock()
	pending, rejected := q.pending, q.rejected
	q.pending, q.anonymous, q.rejected = nil, nil, 0
	q.mu.Unlock()

	var failed uint64
	if len(pending) != 0 {
		entries := make([]gateway.AuditLog, 0, len(pending))
		var count uint64
		for _, item := range pending {
			entry := item.entry
			if item.count > 1 {
				entry.Message = fmt.Sprintf("%s (x%d)", entry.Message, item.count)
			}
			count += item.count
			entries = append(entries, entry)
		}
		writeCtx, cancel := context.WithTimeout(ctx, auditWriteTimeout)
		if err := q.write(writeCtx, entries); err != nil {
			failed = count
		}
		cancel()
	}
	if rejected != 0 || failed != 0 {
		q.report(rejected, failed)
	}
}

func (q *auditQueue) close(ctx context.Context) {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		if q.stop != nil {
			close(q.stop)
		}
	}
	done, cancel := q.done, q.cancel
	q.mu.Unlock()

	if done == nil {
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
		cancel()
	}
}

func writeAuditBatch(ctx context.Context, db dbx.Builder, entries []gateway.AuditLog) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if db == nil {
		return gateway.ErrStoreUnavailable
	}
	const insert = `INSERT INTO audit_logs (id, gateway_user, synthetic_user_id, event, message, remote_ip, method, path,
		status, error_kind, direction, bytes_transferred, duration_ms, upstream_status, response_committed, created) VALUES `
	var query strings.Builder
	query.WriteString(insert)
	params := make(dbx.Params, 16*len(entries))
	for index, entry := range entries {
		if index > 0 {
			query.WriteByte(',')
		}
		query.WriteByte('(')
		values := [...]any{
			core.GenerateDefaultRandomId(), entry.GatewayUserID, entry.SyntheticUserID, entry.Event, entry.Message,
			entry.RemoteIP, entry.Method, entry.Path, entry.Status, entry.ErrorKind, entry.Direction,
			entry.BytesTransferred, entry.DurationMS, entry.UpstreamStatus, entry.ResponseCommitted,
			entry.CreatedAt.UTC().Format(types.DefaultDateLayout),
		}
		for column, value := range values {
			if column > 0 {
				query.WriteByte(',')
			}
			key := "value" + strconv.Itoa(len(params))
			query.WriteString("{:" + key + "}")
			params[key] = value
		}
		query.WriteByte(')')
	}
	_, err := db.NewQuery(query.String()).WithContext(ctx).Bind(params).Execute()
	return err
}
