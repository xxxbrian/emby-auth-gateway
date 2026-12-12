package adminapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminauth"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminmedia"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminquery"
	"github.com/xxxbrian/emby-auth-gateway/internal/gateway"
)

func recordSession(t *testing.T, app core.App, h http.Handler) *http.Cookie {
	t.Helper()
	su := createSuperuser(t, app, "records@example.test", "SuperSecret1!")
	token, err := su.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"token": token})
	rr := httptest.NewRecorder()
	req := withSameOrigin(httptest.NewRequest(http.MethodPost, "/admin/api/v1/session", bytes.NewReader(body)))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)
	for _, c := range rr.Result().Cookies() {
		if c.Name == adminauth.CookieDev || c.Name == adminauth.CookieSecure {
			return c
		}
	}
	t.Fatal("session cookie not issued")
	return nil
}

func TestAuditFilteredAPIAndDetail(t *testing.T) {
	app := newTestApp(t)
	h := buildHandler(t, app, adminauth.NewStore(20))
	cookie := recordSession(t, app, h)
	col, err := app.FindCollectionByNameOrId("audit_logs")
	if err != nil {
		t.Fatal(err)
	}
	r := core.NewRecord(col)
	r.Set("event", "proxy_media_upstream_failed")
	r.Set("error_kind", "upstream_unexpected_eof")
	r.Set("status", 206)
	r.Set("response_committed", true)
	r.Set("direction", "upstream")
	r.Set("message", "upstream failed token=never-expose")
	r.Set("path", "/emby/Videos/123/stream?api_key=never-expose")
	if err := app.Save(r); err != nil {
		t.Fatal(err)
	}
	q := url.Values{"view": {"errors"}, "direction": {"upstream"}, "from": {time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)}, "to": {time.Now().Add(time.Second).UTC().Format(time.RFC3339Nano)}}
	rr := phase2Get(t, h, cookie, "/admin/api/v1/audit?"+q.Encode())
	if rr.Code != 200 {
		t.Fatalf("audit: %d %s", rr.Code, rr.Body.String())
	}
	var page adminquery.AuditPage
	if err := json.Unmarshal(rr.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || !page.Items[0].IsError || !page.Items[0].ResponseCommitted {
		t.Fatalf("missing interrupted transfer: %+v", page)
	}
	rr = phase2Get(t, h, cookie, "/admin/api/v1/audit/"+r.Id)
	if rr.Code != 200 || strings.Contains(rr.Body.String(), "never-expose") {
		t.Fatalf("detail: %d %s", rr.Code, rr.Body.String())
	}
	rr = phase2Get(t, h, cookie, "/admin/api/v1/audit/missing")
	if rr.Code != 404 {
		t.Fatalf("missing detail: %d", rr.Code)
	}
	q.Set("direction", "arbitrary")
	rr = phase2Get(t, h, cookie, "/admin/api/v1/audit?"+q.Encode())
	if rr.Code != 400 {
		t.Fatalf("invalid filter: %d", rr.Code)
	}
}

func TestUserMediaAPIUnknownUserAndReadOnlyState(t *testing.T) {
	app := newTestApp(t)
	h := buildHandler(t, app, adminauth.NewStore(20))
	cookie := recordSession(t, app, h)
	col, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		t.Fatal(err)
	}
	u := core.NewRecord(col)
	u.SetEmail("viewer@example.test")
	u.SetPassword("Password1234!")
	u.Set("username", "viewer")
	u.Set("synthetic_user_id", "viewer-synthetic")
	u.Set("enabled", true)
	if err := app.Save(u); err != nil {
		t.Fatal(err)
	}
	col, err = app.FindCollectionByNameOrId("user_item_data")
	if err != nil {
		t.Fatal(err)
	}
	r := core.NewRecord(col)
	r.Set("gateway_user", u.Id)
	r.Set("item_id", "123")
	r.Set("item_name", "Local title")
	r.Set("playback_position_ticks", 123000000)
	r.Set("run_time_ticks", 600000000)
	r.Set("is_favorite", true)
	if err := app.Save(r); err != nil {
		t.Fatal(err)
	}
	before := r.GetString("updated")
	rr := phase2Get(t, h, cookie, "/admin/api/v1/users/"+u.Id+"/media?view=resume")
	if rr.Code != 200 {
		t.Fatalf("user media: %d %s", rr.Code, rr.Body.String())
	}
	var page adminquery.UserMediaPage
	if err := json.Unmarshal(rr.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].PositionTicks != 123000000 || !page.Items[0].IsFavorite {
		t.Fatalf("wrong local state: %+v", page)
	}
	after, err := app.FindRecordById("user_item_data", r.Id)
	if err != nil {
		t.Fatal(err)
	}
	if after.GetString("updated") != before {
		t.Fatal("read mutated user data")
	}
	rr = phase2Get(t, h, cookie, "/admin/api/v1/users/missing/media")
	if rr.Code != 404 {
		t.Fatalf("missing user: %d", rr.Code)
	}
	rr = phase2Get(t, h, cookie, "/admin/api/v1/users/"+u.Id+"/media?view=wrong")
	if rr.Code != 400 {
		t.Fatalf("invalid view: %d", rr.Code)
	}
}

func TestUserMediaDoesNotAssociateReusedItemID(t *testing.T) {
	app := newTestApp(t)
	srv, err := New(Config{App: app, AcquireReconfigure: noMediaGate, Media: adminmedia.New(adminMediaReaderStub{}), MatchMediaIdentity: gateway.MediaFingerprintMatches})
	if err != nil {
		t.Fatal(err)
	}
	router, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	srv.Mount(router)
	h, err := router.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	cookie := recordSession(t, app, h)
	col, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		t.Fatal(err)
	}
	u := core.NewRecord(col)
	u.SetEmail("identity@example.test")
	u.SetPassword("Password1234!")
	u.Set("username", "identity")
	u.Set("synthetic_user_id", "identity-synthetic")
	u.Set("enabled", true)
	if err := app.Save(u); err != nil {
		t.Fatal(err)
	}
	col, err = app.FindCollectionByNameOrId("user_item_data")
	if err != nil {
		t.Fatal(err)
	}
	r := core.NewRecord(col)
	r.Set("gateway_user", u.Id)
	r.Set("item_id", "a")
	r.Set("item_name", "Old resource")
	r.Set("fingerprint", "type=Movie|name=Old resource")
	r.Set("playback_position_ticks", 10000000)
	if err := app.Save(r); err != nil {
		t.Fatal(err)
	}
	for _, compatible := range []bool{false, true} {
		if compatible {
			r.Set("fingerprint", "type=Episode|name=Old resource")
			if err := app.Save(r); err != nil {
				t.Fatal(err)
			}
		}
		before := r.GetString("updated")
		rr := phase2Get(t, h, cookie, "/admin/api/v1/users/"+u.Id+"/media?view=resume")
		if rr.Code != 200 {
			t.Fatalf("user media: %d %s", rr.Code, rr.Body.String())
		}
		var page adminquery.UserMediaPage
		if err := json.Unmarshal(rr.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != 1 {
			t.Fatalf("lost saved local state: %+v", page)
		}
		row := page.Items[0]
		if compatible && row.SourceRef != "source-a" {
			t.Fatalf("compatible identity not linked: %+v", row)
		}
		if !compatible && (row.SourceRef != "" || row.MetadataStatus != "identity_mismatch") {
			t.Fatalf("reused ID incorrectly linked: %+v", row)
		}
		if strings.Contains(rr.Body.String(), "fingerprint") {
			t.Fatal("internal fingerprint leaked")
		}
		after, err := app.FindRecordById("user_item_data", r.Id)
		if err != nil {
			t.Fatal(err)
		}
		if after.GetString("updated") != before || !after.GetDateTime("orphaned_at").IsZero() {
			t.Fatal("Admin read repaired/mutated local state")
		}
	}
}

// deadlineMediaReader mimics the production source adapter: an expired
// caller context cannot read the store at all. Its catalogue fetch blocks
// until the fetch context ends, so the caller's deadline always wins.
type deadlineMediaReader struct{}

func (deadlineMediaReader) AdminMediaSourceRef(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return "source-a", nil
}
func (deadlineMediaReader) AdminMediaItems(ctx context.Context, _ string, ids []string, _ bool) ([]byte, int, error) {
	<-ctx.Done()
	return nil, 0, ctx.Err()
}
func (deadlineMediaReader) AdminMediaImage(ctx context.Context, _, _, _, _ string) ([]byte, string, int, error) {
	return nil, "", 503, context.DeadlineExceeded
}

// mountUserMedia wires one enabled user with one saved playback row behind
// the given media reader — the shared fixture for handleUserMedia tests.
func mountUserMedia(t *testing.T, reader adminmedia.Reader) (http.Handler, *http.Cookie, string) {
	t.Helper()
	app := newTestApp(t)
	h, cookie := mountUserMediaServer(t, app, reader)
	userID, _ := seedUserMediaState(t, app, "media")
	return h, cookie, userID
}

func mountUserMediaServer(t *testing.T, app core.App, reader adminmedia.Reader) (http.Handler, *http.Cookie) {
	t.Helper()
	srv, err := New(Config{App: app, AcquireReconfigure: noMediaGate, Media: adminmedia.New(reader), MatchMediaIdentity: gateway.MediaFingerprintMatches})
	must(t, err)
	router, err := apis.NewRouter(app)
	must(t, err)
	srv.Mount(router)
	h, err := router.BuildMux()
	must(t, err)
	return h, recordSession(t, app, h)
}

// seedUserMediaState creates one enabled user with one saved playback row
// that is visible in both the resume and recent views.
func seedUserMediaState(t *testing.T, app core.App, name string) (string, *core.Record) {
	t.Helper()
	col, err := app.FindCollectionByNameOrId("users")
	must(t, err)
	u := core.NewRecord(col)
	u.SetEmail(name + "@example.test")
	u.SetPassword("Password1234!")
	u.Set("username", name)
	u.Set("synthetic_user_id", name+"-synthetic")
	u.Set("enabled", true)
	must(t, app.Save(u))
	col, err = app.FindCollectionByNameOrId("user_item_data")
	must(t, err)
	r := core.NewRecord(col)
	r.Set("gateway_user", u.Id)
	r.Set("item_id", "a")
	r.Set("item_name", "Saved episode")
	r.Set("playback_position_ticks", 10000000)
	r.Set("last_played_date", time.Now().Add(-time.Minute))
	must(t, app.Save(r))
	return u.Id, r
}

func readUserMediaRow(t *testing.T, h http.Handler, cookie *http.Cookie, userID, view string) adminquery.UserMediaItem {
	t.Helper()
	rr := phase2Get(t, h, cookie, "/admin/api/v1/users/"+userID+"/media?view="+view)
	if rr.Code != 200 {
		t.Fatalf("user media: %d %s", rr.Code, rr.Body.String())
	}
	var page adminquery.UserMediaPage
	must(t, json.Unmarshal(rr.Body.Bytes(), &page))
	if len(page.Items) != 1 {
		t.Fatalf("lost saved local state: %+v", page)
	}
	return page.Items[0]
}

func TestUserMediaDeadlineDoesNotMarkRowsSourceChanged(t *testing.T) {
	// A catalogue read that outlives the caller's deadline must stay an
	// unknown: re-proving source identity under an expired context is what
	// mislabeled timed-out rows as source_changed.
	h, cookie, userID := mountUserMedia(t, deadlineMediaReader{})
	if row := readUserMediaRow(t, h, cookie, userID, "resume"); row.MetadataStatus != "unavailable" {
		t.Fatalf("caller deadline mislabeled the row: metadata_status = %q, want unavailable: %+v", row.MetadataStatus, row)
	}
}

func TestUserMediaGenuineSourceChangeClearsReferences(t *testing.T) {
	// Distinguishing errors from mismatches must not weaken the genuine
	// change path: a proven different source strips references and the
	// rows read as source_changed.
	h, cookie, userID := mountUserMedia(t, &flipMediaReader{})
	if row := readUserMediaRow(t, h, cookie, userID, "resume"); row.SourceRef != "" || row.MetadataStatus != "source_changed" {
		t.Fatalf("genuine source change not surfaced: %+v", row)
	}
}

func TestUserMediaOrphanedRowSurvivesSourceChange(t *testing.T) {
	// Orphaned rows keep their own state when the source changes: the
	// rewrite loop must skip them instead of reclassifying them.
	app := newTestApp(t)
	h, cookie := mountUserMediaServer(t, app, &flipMediaReader{})
	userID, row := seedUserMediaState(t, app, "media")
	row.Set("orphaned_at", time.Now())
	must(t, app.Save(row))

	item := readUserMediaRow(t, h, cookie, userID, "recent")
	if !item.Orphaned || item.SourceRef != "" || item.MetadataStatus != "" {
		t.Fatalf("orphaned row rewritten by the source change: %+v", item)
	}
}

func TestUserMediaUnverifiedSourceReadsUnavailable(t *testing.T) {
	// An unverified source — a failed initial lookup or a recheck cancelled
	// with the request — classifies rows unavailable; references that were
	// never re-verified do not survive.
	unavailable := func(row adminquery.UserMediaItem) bool {
		return row.SourceRef == "" && row.MetadataStatus == "unavailable"
	}

	h, cookie, userID := mountUserMedia(t, &probeMediaReader{err: context.DeadlineExceeded})
	if row := readUserMediaRow(t, h, cookie, userID, "resume"); !unavailable(row) {
		t.Fatalf("failed initial lookup misclassified: %+v", row)
	}

	// An empty catalogue proves absence only while its source is verified.
	for _, tc := range []struct {
		err  error
		want string
	}{
		{nil, "missing"},
		{context.DeadlineExceeded, "unavailable"},
		{context.Canceled, "unavailable"},
	} {
		reader := &probeMediaReader{empty: true, at: 4, err: tc.err}
		h, cookie, userID := mountUserMedia(t, reader)
		row := readUserMediaRow(t, h, cookie, userID, "resume")
		if reader.calls != 4 || row.SourceRef != "" || row.MetadataStatus != tc.want {
			t.Fatalf("final lookup %v after %d reads: got %+v, want %s", tc.err, reader.calls, row, tc.want)
		}
	}

	probe := &probeMediaReader{at: 3}
	app := newTestApp(t)
	h, cookie = mountUserMediaServer(t, app, probe)
	userID, _ = seedUserMediaState(t, app, "media")
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin/api/v1/users/"+userID+"/media?view=resume", nil)
	ctx, cancel := context.WithCancel(req.Context())
	probe.cancel = cancel
	req.AddCookie(cookie)
	h.ServeHTTP(rr, req.WithContext(ctx))
	var page adminquery.UserMediaPage
	must(t, json.Unmarshal(rr.Body.Bytes(), &page))
	if len(page.Items) != 1 || !unavailable(page.Items[0]) {
		t.Fatalf("cancelled request kept unverified references: %+v", page.Items)
	}
}

// The handler checks the source around a catalogue read that also verifies
// the source twice. Call 3 closes the catalogue read, call 4 closes the page.
type probeMediaReader struct {
	flipMediaReader
	cancel context.CancelFunc
	err    error
	empty  bool
	at     int
	calls  int
}

func (p *probeMediaReader) AdminMediaItems(ctx context.Context, source string, ids []string, detail bool) ([]byte, int, error) {
	if p.empty {
		return []byte(`{"Items":[]}`), http.StatusOK, nil
	}
	return p.flipMediaReader.AdminMediaItems(ctx, source, ids, detail)
}

func (p *probeMediaReader) AdminMediaSourceRef(ctx context.Context) (string, error) {
	p.calls++
	if p.err != nil && (p.at == 0 || p.calls == p.at) {
		return "", p.err
	}
	if p.calls == p.at && p.cancel != nil {
		p.cancel()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return "source-a", nil
}

// flipMediaReader reports a source that changes between the first read and
// the final recheck, while its catalogue data itself stays fetchable.
type flipMediaReader struct{ calls int }

func (f *flipMediaReader) AdminMediaSourceRef(context.Context) (string, error) {
	f.calls++
	if f.calls == 1 {
		return "source-a", nil
	}
	return "source-b", nil
}
func (f *flipMediaReader) AdminMediaItems(context.Context, string, []string, bool) ([]byte, int, error) {
	return []byte(`{"Items":[{"Id":"a","Type":"Episode","Name":"Genuine episode"}]}`), 200, nil
}
func (f *flipMediaReader) AdminMediaImage(context.Context, string, string, string, string) ([]byte, string, int, error) {
	return nil, "", 404, nil
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
