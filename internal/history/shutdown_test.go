package history

import (
	"context"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
)

func TestRecorderShutdownFlushesAndMergesPartialMinute(t *testing.T) {
	t.Parallel()
	app := historyApp(t)
	now := t0.Add(5 * time.Second)
	playback := telemetry.Playback{SessionID: "s1", UserID: "u1", ItemID: "item-1", StartedAt: t0, LastSeen: now}
	first := &fakeSource{boot: "boot-a", playbacks: []telemetry.Playback{playback}, minutes: map[int64]telemetry.MinuteSample{
		t0.Unix(): {BootID: "boot-a", Requests: 10, PeakMbpsOut: 5},
	}}
	recorder := newTestRecorder(app, first, &now)
	recorder.Step(now)
	now = t0.Add(15 * time.Second)
	first.playbacks[0].LastSeen, first.playbacks[0].PositionTicks = now, 40
	first.ended = []telemetry.TransferEnd{{ID: 1, SessionID: "s1", UserID: "u1", ItemID: "item-1", BytesOut: 1337}}
	first.completions = make([]telemetry.MediaBufferCompletionDTO, telemetry.MediaBufferCompletionCapacity)
	for index := range first.completions {
		first.completions[index].Outcome = telemetry.OutcomeSuccess
	}
	first.completions[len(first.completions)-1] = telemetry.MediaBufferCompletionDTO{
		BootID: "boot-a", StreamID: "last-problem", Outcome: telemetry.OutcomeUpstreamError,
		StartedAt: t0, CompletedAt: now,
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	recorder.Run(ctx)
	record, err := app.FindFirstRecordByFilter(collectionPlaybacks, "item_id = 'item-1'")
	if err != nil {
		t.Fatal(err)
	}
	if record.GetInt("position_ticks") != 40 || record.GetInt("bytes_out") != 1337 {
		t.Errorf("shutdown playback = %v", record.FieldsData())
	}
	if count := countRows(t, app, collectionStreams, "1=1"); count != 1 {
		t.Errorf("shutdown persisted %d streams, want 1 (status %+v)", count, recorder.Status())
	}

	now = t0.Add(35 * time.Second)
	second := &fakeSource{boot: "boot-b", minutes: map[int64]telemetry.MinuteSample{
		t0.Unix(): {BootID: "boot-b", Requests: 7, PeakMbpsOut: 9},
	}}
	newTestRecorder(app, second, &now).Run(ctx)
	record, err = app.FindFirstRecordByFilter(collectionRollups, "resolution = '1m'")
	if err != nil {
		t.Fatal(err)
	}
	if record.GetInt("requests") != 17 || record.GetInt("samples") != 1 || record.GetFloat("mbps_out_peak") != 9 || record.GetString("boot_id") != "boot-b" {
		t.Fatalf("merged shutdown minute = %v", record.FieldsData())
	}
	if count := countRows(t, app, collectionPlaybacks, "end_reason = 'interrupted'"); count != 1 {
		t.Fatalf("interrupted playbacks = %d, want 1", count)
	}
}

func TestRecorderRetriesRolledBackCycle(t *testing.T) {
	t.Parallel()
	app := historyApp(t)
	if _, err := app.DB().NewQuery(`CREATE TRIGGER fail_history_cycle BEFORE INSERT ON media_streams
		BEGIN SELECT RAISE(ROLLBACK, 'history cycle rejected'); END`).Execute(); err != nil {
		t.Fatal(err)
	}
	src := &fakeSource{boot: "boot-a", minutes: map[int64]telemetry.MinuteSample{
		t0.Unix(): {BootID: "boot-a", Requests: 10},
	}}
	now := t0.Add(10 * time.Second)
	recorder := newTestRecorder(app, src, &now)
	recorder.Step(now)
	now = t0.Add(time.Minute + minuteGrace)
	src.stopped = []telemetry.Playback{{SessionID: "s1", UserID: "u1", ItemID: "item-1", StartedAt: t0, LastSeen: now}}
	src.completions = []telemetry.MediaBufferCompletionDTO{{
		BootID: "boot-a", StreamID: "problem", Outcome: telemetry.OutcomeUpstreamError, StartedAt: t0, CompletedAt: now,
	}}
	recorder.Step(now)
	if recorder.streamCursor != 0 {
		t.Errorf("rolled-back stream cursor = %d, want 0", recorder.streamCursor)
	}
	for _, collection := range []string{collectionRollups, collectionPlaybacks, collectionStreams} {
		if count := countRows(t, app, collection, "1=1"); count != 0 {
			t.Errorf("rolled-back %s rows = %d, want 0", collection, count)
		}
	}
	if _, err := app.DB().NewQuery("DROP TRIGGER fail_history_cycle").Execute(); err != nil {
		t.Fatal(err)
	}
	recorder.Step(now.Add(time.Second))
	for _, collection := range []string{collectionRollups, collectionPlaybacks, collectionStreams} {
		if count := countRows(t, app, collection, "1=1"); count != 1 {
			t.Errorf("retried %s rows = %d, want 1", collection, count)
		}
	}
	if recorder.streamCursor != 1 {
		t.Fatalf("committed stream cursor = %d, want 1", recorder.streamCursor)
	}
}

func TestRecorderRefoldsLateMinuteBeforeLatestHour(t *testing.T) {
	t.Parallel()
	app := historyApp(t)
	seedMinutes(t, app, t0, 1, "boot-a", 10)
	seedMinutes(t, app, t0.Add(time.Hour), 1, "boot-a", 20)
	now := t0.Add(3 * time.Hour)
	recorder := newTestRecorder(app, &fakeSource{boot: "boot-a"}, &now)
	recorder.Step(now)
	recorder.pendingMinutes = []minuteRow{{bucket: t0.Add(time.Minute), row: rollupRow{BootID: "boot-a", Requests: 30, Samples: 1}}}
	recorder.Step(now)
	record, err := app.FindFirstRecordByFilter(collectionRollups, "resolution = '1h' && requests = 40")
	if err != nil {
		t.Fatal(err)
	}
	if record.GetInt("samples") != 2 || !record.GetDateTime("bucket").Time().Equal(t0) {
		t.Fatalf("refolded hour = %v", record.FieldsData())
	}
}

func TestRecorderCancelsWhileWaitingForSQLiteWriter(t *testing.T) {
	t.Parallel()
	app := historyApp(t)
	now := t0.Add(time.Minute + minuteGrace)
	recorder := newTestRecorder(app, &fakeSource{boot: "boot-a", minutes: map[int64]telemetry.MinuteSample{
		t0.Unix(): {BootID: "boot-a", Requests: 10},
	}}, &now)
	recorder.nextMinute = t0
	tx, err := recorder.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		recorder.step(ctx, now, false)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		_ = tx.Rollback()
		<-done
		t.Fatal("recorder waited for SQLite writer past its deadline")
	}
	if status := recorder.Status(); status.WriteErrors != 1 || status.LastMinute != nil || len(recorder.pendingMinutes) != 1 {
		t.Fatalf("canceled recorder status = %+v, pending minutes = %d", status, len(recorder.pendingMinutes))
	}
}
