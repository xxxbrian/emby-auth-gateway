package history

import (
	"strconv"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
)

func TestRecorderKeepsPlaybackShorterThanOneCycle(t *testing.T) {
	app := historyApp(t)
	// Started, sent bytes and stopped between two cycles: telemetry never
	// listed it as active, only handed off the stop and the ended transfer.
	src := &fakeSource{boot: "boot-a",
		stopped: []telemetry.Playback{{SessionID: "s1", UserID: "u1", ItemID: "item-1", ItemName: "Short", StartPositionTicks: 5, PositionTicks: 30_000_000, StartedAt: t0, LastSeen: t0.Add(3 * time.Second)}},
		ended:   []telemetry.TransferEnd{{ID: 7, SessionID: "s1", UserID: "u1", ItemID: "item-1", StartedAt: t0, BytesOut: 4000}},
	}
	now := t0.Add(9 * time.Second)
	r := newTestRecorder(app, src, &now)
	r.Step(now)
	rec, err := app.FindFirstRecordByFilter(collectionPlaybacks, "item_id = 'item-1'")
	if err != nil {
		t.Fatal(err)
	}
	if rec.GetString("end_reason") != "ended" || !rec.GetDateTime("ended_at").Time().Equal(t0.Add(3*time.Second)) ||
		rec.GetInt("position_ticks") != 30_000_000 || rec.GetInt("start_position_ticks") != 5 || rec.GetInt("bytes_out") != 4000 {
		t.Fatalf("short playback = %v", rec.FieldsData())
	}
}

func TestRecorderAddsTailBytesAfterStop(t *testing.T) {
	app := historyApp(t)
	p := telemetry.Playback{SessionID: "s1", UserID: "u1", ItemID: "item-1", PositionTicks: 10, StartedAt: t0, LastSeen: t0}
	src := &fakeSource{boot: "boot-a", playbacks: []telemetry.Playback{p}, transfers: []telemetry.Transfer{{ID: 1, SessionID: "s1", UserID: "u1", ItemID: "item-1", BytesOut: 1000}}}
	now := t0.Add(5 * time.Second)
	r := newTestRecorder(app, src, &now)
	r.Step(now)

	// Stop reported with a newer position while the transfer still runs.
	stopped := p
	stopped.PositionTicks, stopped.LastSeen = 90, t0.Add(12*time.Second)
	src.playbacks, src.stopped = nil, []telemetry.Playback{stopped}
	src.transfers[0].BytesOut = 1500
	now = t0.Add(15 * time.Second)
	r.Step(now)
	rec, err := app.FindFirstRecordByFilter(collectionPlaybacks, "item_id = 'item-1'")
	if err != nil {
		t.Fatal(err)
	}
	if rec.GetString("end_reason") != "ended" || rec.GetInt("position_ticks") != 90 || rec.GetInt("bytes_out") != 1500 {
		t.Fatalf("at stop = %v", rec.FieldsData())
	}

	// The transfer finishes after the stop; its final bytes still count.
	src.transfers, src.ended = nil, []telemetry.TransferEnd{{ID: 1, SessionID: "s1", UserID: "u1", ItemID: "item-1", BytesOut: 2000}}
	now = t0.Add(25 * time.Second)
	r.Step(now)
	rec, _ = app.FindRecordById(collectionPlaybacks, rec.Id)
	if rec.GetInt("bytes_out") != 2000 {
		t.Fatalf("tail bytes = %v", rec.FieldsData())
	}
	now = now.Add(endedGrace)
	r.Step(now)
	if len(r.playbacks) != 0 || len(r.transferBytes) != 0 {
		t.Fatalf("ended state kept: %d playbacks, %d transfers", len(r.playbacks), len(r.transferBytes))
	}
}

func TestRecorderCountsBytesSentBeforeTheFirstReport(t *testing.T) {
	app := historyApp(t)
	src := &fakeSource{boot: "boot-a", transfers: []telemetry.Transfer{{ID: 3, SessionID: "s1", UserID: "u1", ItemID: "item-1", BytesOut: 500}}}
	now := t0.Add(5 * time.Second)
	r := newTestRecorder(app, src, &now)
	r.Step(now)
	src.playbacks = []telemetry.Playback{{SessionID: "s1", UserID: "u1", ItemID: "item-1", StartedAt: t0.Add(6 * time.Second), LastSeen: t0.Add(6 * time.Second)}}
	src.transfers[0].BytesOut = 800
	now = t0.Add(15 * time.Second)
	r.Step(now)
	rec, err := app.FindFirstRecordByFilter(collectionPlaybacks, "item_id = 'item-1'")
	if err != nil || rec.GetInt("bytes_out") != 800 {
		t.Fatalf("bytes = %v, %v", rec, err)
	}
}

func TestSameUserFallbackPicksMostRecentPlayback(t *testing.T) {
	for i := 0; i < 20; i++ {
		r := &Recorder{playbacks: map[string]*trackedPlayback{}}
		for j, start := range []time.Time{t0, t0.Add(10 * time.Second), t0.Add(5 * time.Second)} {
			key := "k" + strconv.Itoa(j)
			col := &core.Collection{}
			r.playbacks[key] = &trackedPlayback{key: key, record: core.NewRecord(col), sessionID: "s" + strconv.Itoa(j), userID: "u1", itemID: "item-1", startedAt: start}
		}
		if !r.addBytes("other-session", "u1", "item-1", 100) {
			t.Fatal("no match")
		}
		for key, tp := range r.playbacks {
			want := 0
			if key == "k1" {
				want = 100
			}
			if got := tp.record.GetInt("bytes_out"); got != want {
				t.Fatalf("run %d: %s got %d want %d", i, key, got, want)
			}
		}
		// A session match beats a more recent same-user playback.
		if !r.addBytes("s0", "u1", "item-1", 7) || r.playbacks["k0"].record.GetInt("bytes_out") != 7 {
			t.Fatal("session match not preferred")
		}
	}
}

func TestRecorderPersistsAllTelemetryKindsInOneCycle(t *testing.T) {
	app := historyApp(t)
	str := func(s string) *string { return &s }
	src := &fakeSource{boot: "boot-a",
		minutes:     map[int64]telemetry.MinuteSample{t0.Unix(): {Start: t0, BootID: "boot-a", Requests: 3}},
		playbacks:   []telemetry.Playback{{SessionID: "s1", UserID: "u1", ItemID: "item-1", StartedAt: t0, LastSeen: t0}},
		completions: []telemetry.MediaBufferCompletionDTO{{BootID: "boot-a", StreamID: "1", ItemID: str("item-1"), Outcome: telemetry.OutcomeUpstreamError, CompletedAt: t0}},
	}
	now := t0.Add(70 * time.Second)
	r := newTestRecorder(app, src, &now)
	r.nextMinute, r.started, r.nextMaintain = t0, true, now.Add(time.Hour)
	r.Step(now)
	if countRows(t, app, collectionRollups, "1=1") != 1 || countRows(t, app, collectionPlaybacks, "1=1") != 1 || countRows(t, app, collectionStreams, "1=1") != 1 {
		t.Fatal("cycle rows missing")
	}
}

func TestProblemStreamPredicateMatchesQuery(t *testing.T) {
	app := historyApp(t)
	col, err := app.FindCollectionByNameOrId(collectionStreams)
	if err != nil {
		t.Fatal(err)
	}
	wait := func(ms int64) telemetry.MediaBufferWaitStat {
		return telemetry.MediaBufferWaitStat{TotalMS: ms * 3, MaxMS: ms}
	}
	cases := []telemetry.MediaBufferCompletionDTO{
		{Outcome: telemetry.OutcomeSuccess},
		{Outcome: telemetry.OutcomeCanceled},
		{Outcome: telemetry.OutcomeDownstreamError, WaitsMS: telemetry.MediaBufferWaits{DownstreamStall: wait(60_000)}},
		{Outcome: telemetry.OutcomeUpstreamError},
		{Outcome: telemetry.OutcomeShortWrite},
		{Outcome: telemetry.OutcomeSuccess, InvariantObserved: true},
		{Outcome: telemetry.OutcomeSuccess, WaitsMS: telemetry.MediaBufferWaits{UpstreamStall: wait(9_999)}},
		{Outcome: telemetry.OutcomeSuccess, WaitsMS: telemetry.MediaBufferWaits{UpstreamStall: wait(10_000)}},
		{Outcome: telemetry.OutcomeSuccess, WaitsMS: telemetry.MediaBufferWaits{ConsumerStarvation: wait(1_999)}},
		{Outcome: telemetry.OutcomeCanceled, WaitsMS: telemetry.MediaBufferWaits{ConsumerStarvation: wait(2_000)}},
		{Outcome: telemetry.OutcomeSuccess, WaitsMS: telemetry.MediaBufferWaits{PoolContention: wait(2_000)}},
		{Outcome: telemetry.OutcomeSuccess, WaitsMS: telemetry.MediaBufferWaits{CloseJoinStall: wait(10_000)}},
		{Outcome: telemetry.OutcomeSuccess, WaitsMS: telemetry.MediaBufferWaits{BufferAcquire: wait(60_000)}},
	}
	want := map[string]bool{}
	for i, c := range cases {
		id := strconv.Itoa(i)
		want[id] = isProblemStream(c)
		rec := core.NewRecord(col)
		rec.Set("boot_id", "boot")
		rec.Set("stream_id", id)
		rec.Set("outcome", string(c.Outcome))
		rec.Set("completed_at", t0)
		rec.Set("invariant_observed", c.InvariantObserved)
		rec.Set("waits", c.WaitsMS)
		if err := app.Save(rec); err != nil {
			t.Fatal(err)
		}
	}
	var ids []string
	if err := app.DB().NewQuery("SELECT stream_id FROM " + collectionStreams + " WHERE " + problemStreams).Column(&ids); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, id := range ids {
		got[id] = true
	}
	problems := 0
	for id, w := range want {
		if got[id] != w {
			t.Fatalf("case %s: query=%v predicate=%v (%+v)", id, got[id], w, cases[mustAtoi(t, id)])
		}
		if w {
			problems++
		}
	}
	if problems != 7 {
		t.Fatalf("predicate selected %d problem cases, want 7", problems)
	}
}

func mustAtoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRecorderKeepsPlaybackCountersFullWidth(t *testing.T) {
	app := historyApp(t)
	// Playback positions beyond 32 bits are ordinary for long media (four
	// hours is 144e9 ticks); counters must round-trip at int64 width so an
	// unchanged report is never written again.
	const position = int64(1) << 33
	const startPosition = int64(1) << 34
	p := telemetry.Playback{SessionID: "s1", UserID: "u1", ItemID: "item-1", PositionTicks: position, StartPositionTicks: startPosition, StartedAt: t0, LastSeen: t0}
	src := &fakeSource{boot: "boot-a", playbacks: []telemetry.Playback{p}, transfers: []telemetry.Transfer{{ID: 1, SessionID: "s1", UserID: "u1", ItemID: "item-1", BytesOut: int64(1) << 33}}}
	now := t0.Add(5 * time.Second)
	r := newTestRecorder(app, src, &now)
	r.Step(now)

	rec, err := app.FindFirstRecordByFilter(collectionPlaybacks, "item_id = 'item-1'")
	if err != nil {
		t.Fatal(err)
	}
	if got := rec.GetInt64("position_ticks"); got != position {
		t.Fatalf("position_ticks = %d, want %d", got, position)
	}
	if got := rec.GetInt64("start_position_ticks"); got != startPosition {
		t.Fatalf("start_position_ticks = %d, want %d", got, startPosition)
	}
	if got := rec.GetInt64("bytes_out"); got != int64(1)<<33 {
		t.Fatalf("bytes_out = %d, want %d", got, int64(1)<<33)
	}

	// A repeated cycle with identical input must not write the row again.
	updated := rec.GetString("updated")
	now = now.Add(playbackWriteEvery + time.Second)
	r.Step(now)
	rec, _ = app.FindRecordById(collectionPlaybacks, rec.Id)
	if rec.GetString("updated") != updated {
		t.Fatalf("unchanged full-width playback was rewritten: updated %q -> %q", updated, rec.GetString("updated"))
	}
}
