package history

import (
	"context"
	"fmt"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

func (r *Recorder) commit(ctx context.Context, now time.Time, batch *cycle, maintain bool) {
	if rows := len(batch.minutes) + len(batch.playbacks) + len(batch.streams); rows > 0 || batch.streamCursor != r.streamCursor || r.closeInterrupted || maintain {
		if err := r.writeCycle(ctx, now, batch, maintain); err != nil {
			r.noteError("write history cycle", err)
			r.pendingMinutes = batch.minutes[max(0, len(batch.minutes)-maxMinutesPerStep):]
			return
		}
	}
	r.closeInterrupted = false
	r.streamCursor = batch.streamCursor
	r.mu.Lock()
	defer r.mu.Unlock()
	if batch.streamGap {
		r.status.StreamGaps++
	}
	if count := len(batch.minutes); count > 0 {
		last := batch.minutes[count-1].bucket
		r.status.LastMinute = &last
	}
	if maintain {
		r.nextMaintain = now.Add(maintenanceInterval)
		r.status.LastMaintenanceAt = &now
	}
}

// writeCycle binds ctx to both writer admission and the transaction's queries.
func (r *Recorder) writeCycle(ctx context.Context, now time.Time, batch *cycle, maintain bool) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	db := ctxDB{tx, ctx}
	if r.closeInterrupted {
		if _, err := db.NewQuery("UPDATE " + collectionPlaybacks + " SET end_reason = 'interrupted', ended_at = last_seen_at WHERE end_reason = '' AND boot_id != {:boot}").
			Bind(dbx.Params{"boot": r.src.BootID()}).Execute(); err != nil {
			return fmt.Errorf("close interrupted playbacks: %w", err)
		}
	}
	for _, minute := range batch.minutes {
		if err := r.upsertRollup(db, resolutionMinute, minute.bucket, minute.row); err != nil {
			return fmt.Errorf("write minute rollup: %w", err)
		}
	}
	saved := make([]*trackedPlayback, 0, len(batch.playbacks))
	for _, playback := range batch.playbacks {
		ok, err := r.saveRecord(db, playback.record)
		if err != nil {
			return fmt.Errorf("write playback: %w", err)
		}
		if ok {
			saved = append(saved, playback)
		}
	}
	for _, stream := range batch.streams {
		if _, err := r.saveRecord(db, stream); err != nil {
			return fmt.Errorf("write media stream: %w", err)
		}
	}
	if err := r.rollupHours(db, now, batch.minutes, maintain); err != nil {
		return fmt.Errorf("hour rollup: %w", err)
	}
	if maintain {
		if err := r.pruneRows(db, now); err != nil {
			return fmt.Errorf("retention: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, playback := range saved {
		playback.record.MarkAsNotNew()
		playback.dirty, playback.urgent, playback.lastWrite = false, false, now
	}
	return nil
}

// saveRecord uses field encodings and validation from the frozen history
// collections. Their primitive fields need no PocketBase relation lookups.
func (r *Recorder) saveRecord(db ctxDB, record *core.Record) (bool, error) {
	for _, field := range record.Collection().Fields {
		if field.GetName() == "id" {
			continue
		}
		if err := field.ValidateValue(db.ctx, nil, record); err != nil {
			r.noteError("invalid "+record.Collection().Name+" row", err)
			return false, nil
		}
	}
	if record.Id == "" {
		record.Id = core.GenerateDefaultRandomId()
	}
	fields, err := record.DBExport(nil)
	if err != nil {
		return false, err
	}
	table := record.Collection().Name
	var query *dbx.Query
	if record.IsNew() {
		query = db.db.Insert(table, fields)
		if table == collectionStreams {
			query = db.NewQuery(query.SQL() + " ON CONFLICT(boot_id, stream_id) DO NOTHING").Bind(query.Params())
		}
	} else {
		delete(fields, "id")
		query = db.db.Update(table, fields, dbx.HashExp{"id": record.Id})
	}
	_, err = query.WithContext(db.ctx).Execute()
	return err == nil, err
}
