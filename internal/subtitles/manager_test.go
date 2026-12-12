package subtitles

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const vtt = "WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nA subtitle\n"

func newManager(t *testing.T, cfg Config) *Manager {
	t.Helper()
	if cfg.Dir == "" {
		cfg.Dir = t.TempDir()
	}
	if cfg.PrepareTimeout == 0 {
		cfg.PrepareTimeout = time.Second
	}
	m, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	return m
}

func input() Input {
	return Input{Owner: "owner", PlaybackID: "play", ItemID: "item", SourceID: "source", SourceKey: "source-key", SourceName: "Title", Size: 50 << 30, Tracks: []Track{{Index: 0, Codec: "subrip", Language: "eng", Name: "English"}}, Valid: func(context.Context) bool { return true }, Fetch: func(context.Context, Track) ([]byte, string, error) { return []byte(vtt), "vtt", nil }}
}

func selected(index int) Selection { return Selection{Playback: true, Probe: true, Index: &index} }

func readReady(t *testing.T, m *Manager, in Input, ready []Ready) string {
	t.Helper()
	if len(ready) != 1 {
		t.Fatalf("ready = %#v, snapshot=%#v", ready, m.Snapshot())
	}
	f, format, err := m.Open(context.Background(), in.Owner, in.ItemID, ready[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if format != "vtt" {
		t.Fatalf("format=%s", format)
	}
	if _, err = f.Seek(7, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestReadyOnlyAndNativeProjectionDoesNoWork(t *testing.T) {
	m := newManager(t, Config{})
	in := input()
	var calls atomic.Int32
	in.Fetch = func(context.Context, Track) ([]byte, string, error) { calls.Add(1); return []byte(vtt), "vtt", nil }
	if got := m.Prepare(context.Background(), in, Selection{}); len(got) != 0 || calls.Load() != 0 || len(m.Snapshot().Jobs) != 0 {
		t.Fatal("catalog projection triggered work")
	}
	ready := m.Prepare(context.Background(), in, Selection{Probe: true})
	if got := readReady(t, m, in, ready); got != vtt {
		t.Fatalf("body=%q", got)
	}
	before := calls.Load()
	if len(m.Prepare(context.Background(), in, Selection{})) != 1 || calls.Load() != before {
		t.Fatal("ready projection did work")
	}
}

func TestOwnerItemRevocationAndMoveIsolation(t *testing.T) {
	m := newManager(t, Config{})
	in := input()
	var valid atomic.Bool
	valid.Store(true)
	in.Valid = func(context.Context) bool { return valid.Load() }
	ready := m.Prepare(context.Background(), in, selected(0))
	_ = readReady(t, m, in, ready)
	for _, pair := range [][2]string{{"other", in.ItemID}, {in.Owner, "other"}} {
		if _, _, err := m.Open(context.Background(), pair[0], pair[1], ready[0].ID); err == nil {
			t.Fatal("grant crossed owner/item boundary")
		}
	}
	peer := in
	peer.Owner = "peer"
	peer.PlaybackID = "peer-play"
	peerReady := m.Prepare(context.Background(), peer, Selection{})
	if len(peerReady) != 1 || peerReady[0].ID == ready[0].ID {
		t.Fatal("grants not viewer scoped")
	}
	m.MovePlayback(in.Owner, in.PlaybackID, "converted-play")
	m.End(in.Owner, in.PlaybackID)
	_ = readReady(t, m, in, ready)
	m.End(in.Owner, "converted-play")
	if _, _, err := m.Open(context.Background(), in.Owner, in.ItemID, ready[0].ID); err == nil {
		t.Fatal("stopped grant remained valid")
	}
	_ = readReady(t, m, peer, peerReady)
	valid.Store(false)
	if _, _, err := m.Open(context.Background(), peer.Owner, peer.ItemID, peerReady[0].ID); err == nil {
		t.Fatal("revoked viewer read cache")
	}
}

func TestConcurrentPreparationDeduplicatesProbe(t *testing.T) {
	m := newManager(t, Config{})
	in := input()
	var calls atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{})
	in.Fetch = func(ctx context.Context, _ Track) ([]byte, string, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			return []byte(vtt), "vtt", nil
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	var wg sync.WaitGroup
	results := make(chan []Ready, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); results <- m.Prepare(context.Background(), in, selected(0)) }()
	}
	<-started
	close(release)
	wg.Wait()
	close(results)
	for r := range results {
		if len(r) != 1 {
			t.Fatalf("ready=%v", r)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("probes=%d", calls.Load())
	}
}

func TestCommittedMKVFixtureNormalDeliveryBothLanguages(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		if os.Getenv("GATEWAY_REQUIRE_FFMPEG_TESTS") == "1" {
			t.Fatal(err)
		}
		t.Skip("ffmpeg is unavailable")
	}
	fixture := filepath.Join("testdata", "indexed-subtitles.mkv")
	st, err := os.Stat(fixture)
	if err != nil {
		t.Fatal(err)
	}
	m := newManager(t, Config{})
	in := input()
	in.Size = st.Size()
	in.Tracks = []Track{
		{Index: 0, Codec: "subrip", Language: "eng", Name: "English"},
		{Index: 1, Codec: "subrip", Language: "chi", Name: "Chinese"},
	}
	in.Fetch = func(ctx context.Context, track Track) ([]byte, string, error) {
		out, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-nostdin", "-v", "error", "-i", fixture, "-map", fmt.Sprintf("0:%d", track.Index), "-f", "webvtt", "-").Output()
		return out, "vtt", err
	}
	m.Prepare(context.Background(), in, selected(0))
	waitIdle(t, m)
	ready := m.Prepare(context.Background(), in, Selection{})
	if len(ready) != 2 {
		t.Fatalf("ready=%#v snapshot=%#v", ready, m.Snapshot())
	}
	byIndex := map[int]Ready{}
	for _, r := range ready {
		byIndex[r.Index] = r
	}
	for _, want := range []struct {
		index        int
		early, later string
	}{
		{0, "English first cue", "English later cue"},
		{1, "第一句中文字幕", "后面的中文字幕"},
	} {
		body := readReady(t, m, in, []Ready{byIndex[want.index]})
		if !strings.Contains(body, "00:01.000 --> 00:02.500\n"+want.early) || !strings.Contains(body, "00:20.000 --> 00:21.000\n"+want.later) {
			t.Fatalf("track %d body=%q", want.index, body)
		}
	}
}

func TestEmptyAndInvalidUpstreamStayHidden(t *testing.T) {
	for _, tc := range []struct {
		name, body, reason string
	}{
		{"empty", "", "upstream_empty"},
		{"header-only", "WEBVTT\n", "upstream_empty"},
		{"html", "<!doctype html><html>upstream error</html>", "invalid_subtitle"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newManager(t, Config{})
			in := input()
			in.Fetch = func(context.Context, Track) ([]byte, string, error) { return []byte(tc.body), "vtt", nil }
			if ready := m.Prepare(context.Background(), in, selected(0)); len(ready) != 0 {
				t.Fatalf("unavailable upstream advertised track: %#v", ready)
			}
			s := m.Snapshot()
			if len(s.Jobs) != 1 || s.Jobs[0].Tracks[0].Reason != tc.reason || s.CacheBytes != 0 {
				t.Fatalf("unexpected snapshot: %#v", s)
			}
		})
	}
}

func TestPinnedArtifactSurvivesFullCache(t *testing.T) {
	m := newManager(t, Config{CacheBytes: int64(len(vtt))})
	in := input()
	ready := m.Prepare(context.Background(), in, selected(0))
	_ = readReady(t, m, in, ready)
	other := input()
	other.Owner = "other"
	other.ItemID = "other-item"
	other.SourceKey = "other-source"
	other.SourceID = "other-source"
	if got := m.Prepare(context.Background(), other, selected(0)); len(got) != 0 {
		t.Fatal("capacity overflow advertised new track")
	}
	_ = readReady(t, m, in, ready)
	if m.Snapshot().CacheBytes > int64(len(vtt)) {
		t.Fatal("cache exceeded hard budget")
	}
	// Ending the leases must release both the document and any failed-lookup
	// protection, so the next prepare can use the whole budget.
	m.End(in.Owner, in.PlaybackID)
	third := other
	third.Owner, third.ItemID, third.SourceID, third.SourceKey = "third", "third-item", "third-source", "third-key"
	if got := m.Prepare(context.Background(), third, selected(0)); len(got) != 1 {
		t.Fatalf("released budget could not be reused: %#v", m.Snapshot())
	}
}

func TestWorkerCapacityAndLastViewerCancellation(t *testing.T) {
	m := newManager(t, Config{Workers: 1, PrepareTimeout: 10 * time.Millisecond})
	in := input()
	started := make(chan struct{})
	canceled := make(chan struct{})
	in.Fetch = func(ctx context.Context, _ Track) ([]byte, string, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		return nil, "", ctx.Err()
	}
	_ = m.Prepare(context.Background(), in, selected(0))
	<-started
	peer := in
	peer.Owner = "peer"
	peer.PlaybackID = "peer-play"
	_ = m.Prepare(context.Background(), peer, selected(0))
	m.End(in.Owner, in.PlaybackID)
	select {
	case <-canceled:
		t.Fatal("one viewer canceled peer work")
	default:
	}
	other := input()
	other.SourceKey = "other-source"
	var calls atomic.Int32
	other.Fetch = func(context.Context, Track) ([]byte, string, error) { calls.Add(1); return []byte(vtt), "vtt", nil }
	if got := m.Prepare(context.Background(), other, selected(0)); len(got) != 0 || calls.Load() != 0 {
		t.Fatal("worker capacity was exceeded")
	}
	m.End(peer.Owner, peer.PlaybackID)
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("last viewer did not cancel work")
	}
}

func TestContextCancellationAndIdempotentClose(t *testing.T) {
	m := newManager(t, Config{})
	in := input()
	started := make(chan struct{})
	in.Fetch = func(ctx context.Context, _ Track) ([]byte, string, error) {
		close(started)
		<-ctx.Done()
		return nil, "", ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Prepare(ctx, in, selected(0)); close(done) }()
	<-started
	cancel()
	<-done
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if got := m.Prepare(context.Background(), in, selected(0)); len(got) != 0 {
		t.Fatal("closed manager admitted work")
	}
}

func TestStoreOwnershipLockAndPersistenceBounds(t *testing.T) {
	dir := t.TempDir()
	m, err := New(Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if second, err := New(Config{Dir: dir}); err == nil {
		_ = second.Close()
		t.Fatal("two managers shared storage")
	}
	_ = m.Close()
	other := t.TempDir()
	cache := filepath.Join(other, "eag-subtitle-artifacts-v1")
	if err = os.Mkdir(cache, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(cache, "unrelated")
	if err = os.WriteFile(file, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if bad, err := New(Config{Dir: other}); err == nil {
		_ = bad.Close()
		t.Fatal("foreign directory accepted")
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "keep" {
		t.Fatal("foreign file changed")
	}
}

func TestTextValidation(t *testing.T) {
	for _, tc := range []struct {
		name, format, data string
		valid              bool
	}{
		{"vtt", "vtt", vtt, true}, {"srt", "srt", "1\n00:00:01,000 --> 00:00:03,000\nText\n", true},
		{"ass", "ass", "[Script Info]\nTitle: Test\n[Events]\nDialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,Text\n", true},
		{"empty", "vtt", "", false}, {"header-only", "vtt", "WEBVTT\n", false}, {"html", "vtt", "<!doctype html><html>failure</html>", false}, {"binary", "subrip", "\x00abc", false}, {"image", "pgssub", "nonempty", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, format, cues, err := normalizeText([]byte(tc.data), tc.format)
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v err=%v", tc.valid, err)
			}
			if tc.valid && (len(data) == 0 || cues == 0 || format != "vtt" && format != "ass") {
				t.Fatal("invalid normalized result")
			}
		})
	}
}

func TestSRTTimingLinesAreNormalizedOnEveryCue(t *testing.T) {
	// An empty cue still emits its timing line; WebVTT rejects comma decimals.
	// Trailing cue settings are not timestamps and must survive untouched.
	input := "1\n00:00:01,000 --> 00:00:03,000\nText\n\n2\n00:00:04,000 --> 00:00:05,000 position:0,0\n\n3\n00:00:06,000 --> 00:00:08,000\nMore\n"
	data, format, _, err := normalizeText([]byte(input), "srt")
	if err != nil {
		t.Fatal(err)
	}
	if format != "vtt" {
		t.Fatalf("format = %q", format)
	}
	output := string(data)
	for _, want := range []string{"00:00:01.000 --> 00:00:03.000", "00:00:04.000 --> 00:00:05.000 position:0,0", "00:00:06.000 --> 00:00:08.000"} {
		if !strings.Contains(output, want) {
			t.Fatalf("normalized output missing %q:\n%s", want, output)
		}
	}
	for _, comma := range []string{"00:00:01,000", "00:00:03,000", "00:00:04,000", "00:00:05,000"} {
		if strings.Contains(output, comma) {
			t.Fatalf("comma decimal %q survived conversion:\n%s", comma, output)
		}
	}
}

// SRT documents keep their emphasis tags and escape every other markup
// character, across more than one cue, with timing and settings preserved.
// WebVTT tag names are lowercase, so mixed-case SRT tags are rewritten in that
// spelling: the Emby Web overlay parser and VTTCue.getCueAsHTML only build
// emphasis for lowercase tags.
func TestSRTNormalizationEscapesLiteralMarkup(t *testing.T) {
	source := "1\n00:00:01,000 --> 00:00:03,000 position:50%\n<I>Italic</I> <B>bold</B> <U>under</U> 1 < 2 & 3 > 2 <script>x</script>\n\n" +
		"2\n00:00:05,000 --> 00:00:07,000\n<i>Up</i> A & B < C > D\n"
	data, format, cues, err := normalizeText([]byte(source), "srt")
	if err != nil || format != "vtt" || cues != 2 {
		t.Fatalf("normalized: format=%q cues=%d err=%v", format, cues, err)
	}
	body := string(data)
	for _, want := range []string{
		"<i>Italic</i>", "<b>bold</b>", "<u>under</u>",
		"1 &lt; 2 &amp; 3 &gt; 2", "&lt;script&gt;x&lt;/script&gt;",
		"A &amp; B &lt; C &gt; D",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in %q", want, body)
		}
	}
	for _, absent := range []string{"<script>", "1 < 2", "<I>", "</I>", "<B>", "</B>", "<U>", "</U>"} {
		if strings.Contains(body, absent) {
			t.Fatalf("unexpected %q in %q", absent, body)
		}
	}
	// Timing converts to WebVTT decimals and keeps the cue settings verbatim.
	if !strings.Contains(body, "00:00:01.000 --> 00:00:03.000 position:50%") {
		t.Fatalf("timing or settings changed: %q", body)
	}
	if !strings.Contains(body, "00:00:05.000 --> 00:00:07.000") {
		t.Fatalf("second cue timing changed: %q", body)
	}
}

// A source that omits the blank separator between cues still yields both cues:
// a recognizable timing line ends the payload instead of being escaped as text.
func TestSRTMissingBlankSeparatorKeepsBothCues(t *testing.T) {
	source := "1\n00:00:01,000 --> 00:00:03,000\nFirst cue <i>one</i>\n" +
		"2\n00:00:05,000 --> 00:00:07,000 align:start position:10%\nSecond cue \u00e9\n"
	data, format, cues, err := normalizeText([]byte(source), "srt")
	if err != nil || format != "vtt" || cues != 2 {
		t.Fatalf("normalized: format=%q cues=%d err=%v", format, cues, err)
	}
	body := string(data)
	for _, want := range []string{
		"00:00:01.000 --> 00:00:03.000", "First cue <i>one</i>",
		// The second timing line survives intact, with its trailing settings.
		"00:00:05.000 --> 00:00:07.000 align:start position:10%", "Second cue \u00e9",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in %q", want, body)
		}
	}
	if strings.Count(body, "-->") != 2 {
		t.Fatalf("a timing arrow was rewritten: %q", body)
	}
}

// A font tag is presentation the Web client cannot use, so it is dropped and its
// text stays. Case, attribute count and quoting, nesting, and an unpaired open or
// close tag all behave alike: a font tag carries no state between lines.
func TestSRTFontTagsAreStrippedKeepingText(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"documented", `<font color="red">red</font> Fish &amp; Chips`, `red Fish &amp; Chips`},
		{"upper case", `<FONT COLOR="RED">red</FONT>`, `red`},
		{"many attributes", `<font face="Arial" size="3" color=#ff0000>multi</font>`, `multi`},
		{"bracket in attribute", `<font title="a>b">quoted</font>`, `quoted`},
		{"no attributes", `a <font>b</font> c`, `a b c`},
		{"nested", `<font color="red"><font size="2">deep</font></font>`, `deep`},
		{"open only", `<font color="red">open`, `open`},
		{"close only", `close</font>`, `close`},
		{"spaced close", `<font color="red" >x</font >`, `x`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := escapeSRTCueText(tc.in); got != tc.want {
				t.Fatalf("escape(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// A font tag opened on one line and closed on another keeps both its text lines
// inside the same cue. A line that held nothing but markup is dropped rather
// than written as an empty line, which would end the cue block early.
func TestSRTFontTagAcrossLinesKeepsOneCue(t *testing.T) {
	source := "1\n00:00:01,000 --> 00:00:03,000\n" +
		"<font color=\"red\">\nline one\nline two\n</font>\n\n" +
		"2\n00:00:05,000 --> 00:00:07,000\n<font size=\"2\">three</font>\n"
	data, format, cues, err := normalizeText([]byte(source), "srt")
	if err != nil || format != "vtt" || cues != 2 {
		t.Fatalf("normalized: format=%q cues=%d err=%v", format, cues, err)
	}
	want := "WEBVTT\n\n1\n00:00:01.000 --> 00:00:03.000\nline one\nline two\n\n" +
		"2\n00:00:05.000 --> 00:00:07.000\nthree\n"
	if got := string(data); got != want {
		t.Fatalf("normalized output = %q, want %q", got, want)
	}
}

// An HTML character reference is decoded exactly once and then escaped again, so
// a decoded character can never become markup: an entity that spells a tag stays
// visible text, and a doubled reference still shows one literal entity.
func TestSRTEntitiesDecodeOnceAndStayLiteral(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"ampersand", `Fish &amp; Chips`, `Fish &amp; Chips`},
		{"doubled", `&amp;amp;`, `&amp;amp;`},
		{"tag entity", `&lt;font color="red"&gt;`, `&lt;font color="red"&gt;`},
		{"emphasis entity", `&lt;b&gt;bold&lt;/b&gt;`, `&lt;b&gt;bold&lt;/b&gt;`},
		{"quotes", `&#39;q&#39; &quot;d&quot;`, `'q' "d"`},
		{"numeric", `&#x2014;`, "\u2014"},
		{"unknown entity", `&bogus; &`, `&amp;bogus; &amp;`},
		{"unterminated entity", `a &amp b`, `a &amp; b`},
		{"ordinary words after ampersand", `&ampx &notit;`, `&amp;ampx &amp;notit;`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := escapeSRTCueText(tc.in); got != tc.want {
				t.Fatalf("escape(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// Only the i, b and u emphasis tags WebVTT shares survive. A comparison, a lone
// markup character, and any other tag are cue text and must be displayed.
func TestSRTShowsUnknownMarkupLiterally(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"comparison", `1 < 2 & 3 > 2`, `1 &lt; 2 &amp; 3 &gt; 2`},
		{"script", `<script>x</script>`, `&lt;script&gt;x&lt;/script&gt;`},
		{"font prefix", `<font-size>t</font-size>`, `&lt;font-size&gt;t&lt;/font-size&gt;`},
		{"class tag", `<c.yellow>t</c.yellow>`, `&lt;c.yellow&gt;t&lt;/c.yellow&gt;`},
		{"bold attributes", `<b class="x">t`, `&lt;b class="x"&gt;t`},
		{"brackets", `< >`, `&lt; &gt;`},
		{"unterminated tag", `<font color="red>t`, `&lt;font color="red&gt;t`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := escapeSRTCueText(tc.in); got != tc.want {
				t.Fatalf("escape(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// Malformed markup stays inside its own cue. An unterminated tag or attribute
// quote is escaped as text instead of swallowing the rest of the document, and a
// reference to a control character cannot insert the blank line that separates
// cues.
func TestSRTMalformedMarkupKeepsCueSegmentation(t *testing.T) {
	source := "1\n00:00:01,000 --> 00:00:03,000\n<font color=\"red\nbroken\ntext\n\n" +
		"2\n00:00:05,000 --> 00:00:07,000\n&#10;gap&#10;\n\n" +
		"3\n00:00:09,000 --> 00:00:10,000\n<i>ok</i> &\n"
	data, format, cues, err := normalizeText([]byte(source), "srt")
	if err != nil || format != "vtt" || cues != 3 {
		t.Fatalf("normalized: format=%q cues=%d err=%v", format, cues, err)
	}
	body := string(data)
	for _, want := range []string{
		`&lt;font color="red`, // unterminated tag and quote stay text
		"broken\ntext\n", " gap \n", "<i>ok</i> &amp;\n",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in %q", want, body)
		}
	}
	if strings.Contains(body, `<font`) || strings.Contains(body, "&#10;") {
		t.Fatalf("markup or a reference survived: %q", body)
	}
	// Each cue is one block: a single timing line followed by its payload.
	blocks := strings.Split(strings.TrimPrefix(body, "WEBVTT\n\n"), "\n\n")
	if len(blocks) != 3 {
		t.Fatalf("blocks = %d, want 3: %q", len(blocks), body)
	}
	for i, block := range blocks {
		lines := strings.Split(strings.TrimSuffix(block, "\n"), "\n")
		timing := -1
		for j, line := range lines {
			if timingLine.MatchString(line) {
				timing = j
			}
		}
		if timing < 0 || timing+1 >= len(lines) || strings.TrimSpace(lines[timing+1]) == "" {
			t.Fatalf("block %d is not a cue with payload: %q", i, block)
		}
	}
}

// WebVTT and ASS/SSA payloads are delivered unchanged: only SRT needs escaping.
func TestWebVTTAndASSAreNotRewritten(t *testing.T) {
	vtt := "WEBVTT\n\n00:00:01.000 --> 00:00:03.000\n<i>kept</i> 1 < 2 & 3\n"
	if data, format, _, err := normalizeText([]byte(vtt), "vtt"); err != nil || format != "vtt" || !strings.Contains(string(data), "<i>kept</i> 1 < 2 & 3") {
		t.Fatalf("vtt rewritten: %q err=%v", data, err)
	}
	ass := "[Script Info]\nTitle: T\n[Events]\nDialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,{\\i1}x{\\i0}\n"
	if data, format, _, err := normalizeText([]byte(ass), "ass"); err != nil || format != "ass" || !strings.Contains(string(data), "{\\i1}x{\\i0}") {
		t.Fatalf("ass rewritten: %q err=%v", data, err)
	}
}

func TestProbeBatchPrioritizesSelectedAndExternalTracks(t *testing.T) {
	m := newManager(t, Config{})
	in := input()
	in.Tracks = nil
	for i := 0; i < 32; i++ {
		in.Tracks = append(in.Tracks, Track{Index: i, Codec: "subrip"})
	}
	in.Tracks[31].External = true
	in.Tracks[31].Codec = "ass"
	var mu sync.Mutex
	var calls []int
	in.Fetch = func(_ context.Context, t Track) ([]byte, string, error) {
		mu.Lock()
		calls = append(calls, t.Index)
		mu.Unlock()
		return nil, "vtt", nil
	}
	_ = m.Prepare(context.Background(), in, selected(10))
	mu.Lock()
	if len(calls) != 4 || calls[0] != 10 || calls[1] != 31 {
		mu.Unlock()
		t.Fatalf("probe order/budget: %v", calls)
	}
	calls = nil
	mu.Unlock()
	// A listing projection (no probe, no playback) must not promote its index:
	// the normal selection boundary is what orders worker priority.
	m = newManager(t, Config{})
	projection, index := in, 20
	projection.PlaybackID = "listing"
	_ = m.Prepare(context.Background(), projection, Selection{Index: &index})
	_ = m.Prepare(context.Background(), in, selected(10))
	mu.Lock()
	defer mu.Unlock()
	if len(calls) == 0 || calls[0] != 10 {
		t.Fatalf("listing projection changed priority: %v", calls)
	}
}

func TestSnapshotCopiesAndSanitizesRuntimeData(t *testing.T) {
	m := newManager(t, Config{})
	in := input()
	in.SourceName = "https://upstream/secret?api_key=value"
	in.Tracks[0].Name = "English\ncontrol"
	_ = m.Prepare(context.Background(), in, selected(0))
	first := m.Snapshot()
	if first.Jobs[0].SourceName != "[media source]" || first.Jobs[0].Tracks[0].Name != "Englishcontrol" {
		t.Fatal("snapshot contained unsafe labels")
	}
	first.Jobs[0].Tracks[0].State = "modified"
	if m.Snapshot().Jobs[0].Tracks[0].State == "modified" {
		t.Fatal("snapshot aliases state")
	}
}

func waitIdle(t *testing.T, m *Manager) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for m.HasActiveWork() {
		if time.Now().After(deadline) {
			t.Fatal("worker did not finish")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestSourcePreparationDeadlinePreservesEarlierGrants(t *testing.T) {
	m := newManager(t, Config{})
	first := input()
	ready := m.Prepare(context.Background(), first, selected(0))
	_ = readReady(t, m, first, ready)
	waitIdle(t, m)
	second := first
	second.SourceID, second.SourceKey = "second-source", "second-source-key"
	started := make(chan struct{})
	release := make(chan struct{})
	second.Fetch = func(ctx context.Context, _ Track) ([]byte, string, error) {
		close(started)
		select {
		case <-release:
			return []byte(vtt), "vtt", nil
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if got := m.Prepare(ctx, second, selected(0)); len(got) != 0 {
		t.Fatal("blocked source became ready")
	}
	<-started
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("shared preparation budget did not expire")
	}
	_ = readReady(t, m, first, ready)
	close(release)
	waitIdle(t, m)
	if got := m.Prepare(context.Background(), second, Selection{}); len(got) != 1 {
		t.Fatal("bounded preparation lease was canceled by budget deadline")
	}
	_ = readReady(t, m, first, ready)
}

func TestCanceledPreparationOnlyDetachesItsNewSourceAdmission(t *testing.T) {
	m := newManager(t, Config{})
	first := input()
	ready := m.Prepare(context.Background(), first, selected(0))
	waitIdle(t, m)
	second := first
	second.SourceID, second.SourceKey = "second-source", "second-source-key"
	started, stopped := make(chan struct{}), make(chan struct{})
	second.Fetch = func(ctx context.Context, _ Track) ([]byte, string, error) {
		close(started)
		<-ctx.Done()
		close(stopped)
		return nil, "", ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.Prepare(ctx, second, selected(0)) }()
	<-started
	cancel()
	<-done
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("new canceled admission kept worker alive")
	}
	_ = readReady(t, m, first, ready)
}

func TestCanceledPreviewDoesNotRevokeAnActiveAdmission(t *testing.T) {
	m := newManager(t, Config{})
	in := input()
	ready := m.Prepare(context.Background(), in, selected(0))
	waitIdle(t, m)
	in.Tracks = append(in.Tracks, Track{Index: 1, Codec: "subrip"})
	started, release := make(chan struct{}), make(chan struct{})
	in.Fetch = func(ctx context.Context, track Track) ([]byte, string, error) {
		if track.Index == 0 {
			return []byte(vtt), "vtt", nil
		}
		close(started)
		select {
		case <-release:
			return []byte(vtt), "vtt", nil
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.Prepare(ctx, in, Selection{Probe: true}) }()
	<-started
	cancel()
	<-done
	_ = readReady(t, m, in, ready)
	close(release)
	waitIdle(t, m)
	if got := m.Prepare(context.Background(), in, Selection{}); len(got) != 2 {
		t.Fatal("prior active admission lost its bounded preparation")
	}
}

func TestMovePlaybackMergesDestinationAndSurvivesLateOldStop(t *testing.T) {
	m := newManager(t, Config{})
	old := input()
	old.Tracks = append(old.Tracks, Track{Index: 1, Codec: "subrip", Language: "chi"})
	oldReady := m.Prepare(context.Background(), old, selected(0))
	waitIdle(t, m)
	if len(oldReady) == 0 {
		t.Fatal("old playback has no ready captions")
	}
	current := old
	current.PlaybackID = "new-playback"
	currentReady := m.Prepare(context.Background(), current, selected(1))
	if len(currentReady) != 2 {
		t.Fatalf("new playback captions = %#v", currentReady)
	}
	peer := old
	peer.Owner, peer.PlaybackID = "peer", "peer-playback"
	peerReady := m.Prepare(context.Background(), peer, selected(0))

	m.MovePlayback(old.Owner, old.PlaybackID, current.PlaybackID)
	m.MovePlayback(old.Owner, old.PlaybackID, current.PlaybackID) // duplicate negotiation is harmless
	m.mu.Lock()
	j := m.jobs[hash(old.SourceKey, old.SourceID)]
	v := j.viewers[viewerKey(old.Owner, current.PlaybackID)]
	if len(j.viewers) != 2 || v == nil || v.selected == nil || *v.selected != 1 || v.input.PlaybackID != current.PlaybackID {
		m.mu.Unlock()
		t.Fatal("replacement lost destination selection or retained an old lease")
	}
	m.mu.Unlock()

	m.End(old.Owner, old.PlaybackID) // Emby may stop the replaced encoding late.
	for _, r := range append(oldReady, currentReady...) {
		_ = readReady(t, m, current, []Ready{r})
	}
	for _, r := range peerReady {
		_ = readReady(t, m, peer, []Ready{r})
	}
	m.End(current.Owner, current.PlaybackID)
	for _, r := range append(oldReady, currentReady...) {
		if _, _, err := m.Open(context.Background(), current.Owner, current.ItemID, r.ID); err == nil {
			t.Fatal("new playback stop left a replacement grant active")
		}
	}
	for _, r := range peerReady {
		_ = readReady(t, m, peer, []Ready{r})
	}
}

func blockedPreview(t *testing.T, m *Manager) (Input, <-chan struct{}) {
	t.Helper()
	in := input()
	in.PlaybackID = "preview:item:source"
	started, stopped := make(chan struct{}), make(chan struct{})
	in.Fetch = func(ctx context.Context, _ Track) ([]byte, string, error) {
		close(started)
		<-ctx.Done()
		close(stopped)
		return nil, "", ctx.Err()
	}
	index := 0
	_ = m.Prepare(context.Background(), in, Selection{Probe: true, Index: &index})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("preview did not start probe work")
	}
	return in, stopped
}

func TestActualPlaybackAdoptsPreviewAndLastStopCancelsWork(t *testing.T) {
	m := newManager(t, Config{PrepareTimeout: 10 * time.Millisecond})
	preview, stopped := blockedPreview(t, m)
	actual := preview
	actual.PlaybackID = "actual-playback"
	_ = m.Prepare(context.Background(), actual, selected(0))
	if s := m.Snapshot(); len(s.Jobs) != 1 || s.Jobs[0].Viewers != 1 {
		t.Fatalf("preview lease remained independent: %#v", s)
	}
	m.End(preview.Owner, preview.PlaybackID)
	select {
	case <-stopped:
		t.Fatal("late preview stop canceled actual playback work")
	default:
	}
	m.End(actual.Owner, actual.PlaybackID)
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("last playback stop left preview extraction alive")
	}
	waitIdle(t, m)
}

func TestSelectedPlaybackReusesSuccessfulPreviewFetch(t *testing.T) {
	m := newManager(t, Config{PrepareTimeout: 10 * time.Millisecond})
	preview := input()
	preview.PlaybackID = "preview:item:source"
	release := blockedFetch(t, m, preview, Selection{Probe: true})
	actual := input()
	var refetches atomic.Int32
	actual.Fetch = func(context.Context, Track) ([]byte, string, error) {
		refetches.Add(1)
		return []byte(vtt), "vtt", nil
	}
	m.Prepare(t.Context(), actual, selected(0))
	release()
	waitIdle(t, m)
	if refetches.Load() != 0 {
		t.Fatal("the same track was fetched again after its preview succeeded")
	}
	readReady(t, m, actual, m.Prepare(t.Context(), actual, Selection{}))
}

func TestActualOffRetiresPreviewWithoutCancelingPeerRecovery(t *testing.T) {
	for _, withPeer := range []bool{false, true} {
		m := newManager(t, Config{PrepareTimeout: 10 * time.Millisecond})
		preview, stopped := blockedPreview(t, m)
		index := 0
		peer := preview
		peer.Owner, peer.PlaybackID = "peer", "peer-playback"
		if withPeer {
			_ = m.Prepare(context.Background(), peer, Selection{Playback: true, Index: &index})
		}
		actual := preview
		actual.PlaybackID = "actual-playback"
		off := -1
		_ = m.Prepare(context.Background(), actual, Selection{Playback: true, Index: &off})
		if withPeer {
			select {
			case <-stopped:
				t.Fatal("Off canceled another viewer's recovery")
			default:
			}
			m.End(actual.Owner, actual.PlaybackID)
			select {
			case <-stopped:
				t.Fatal("stopping Off viewer canceled peer")
			default:
			}
			m.End(peer.Owner, peer.PlaybackID)
		}
		select {
		case <-stopped:
		case <-time.After(time.Second):
			t.Fatal("obsolete preview work was not canceled")
		}
		waitIdle(t, m)
	}
}

func TestAdoptedPreviewGrantsFollowActualWithoutAffectingOtherSources(t *testing.T) {
	m := newManager(t, Config{})
	preview := input()
	preview.PlaybackID = "preview:item:source"
	index := 0
	previewReady := m.Prepare(context.Background(), preview, Selection{Probe: true, Index: &index})
	waitIdle(t, m)
	other := preview
	other.SourceID, other.SourceKey, other.PlaybackID = "other-source", "other-key", "other-preview"
	otherReady := m.Prepare(context.Background(), other, Selection{Probe: true})
	waitIdle(t, m)
	peer := preview
	peer.Owner, peer.PlaybackID = "peer", "peer-preview"
	peerReady := m.Prepare(context.Background(), peer, Selection{})
	actual := preview
	actual.PlaybackID = "actual-playback"
	actualReady := m.Prepare(context.Background(), actual, selected(0))
	m.End(preview.Owner, preview.PlaybackID)
	_ = readReady(t, m, actual, previewReady)
	_ = readReady(t, m, actual, actualReady)
	m.End(actual.Owner, actual.PlaybackID)
	if _, _, err := m.Open(context.Background(), actual.Owner, actual.ItemID, previewReady[0].ID); err == nil {
		t.Fatal("adopted preview grant outlived actual playback")
	}
	_ = readReady(t, m, other, otherReady)
	_ = readReady(t, m, peer, peerReady)
}

func TestActualOffCancelsPreviewWhenUpstreamReusesPlaybackID(t *testing.T) {
	m := newManager(t, Config{PrepareTimeout: 10 * time.Millisecond})
	preview, stopped := blockedPreview(t, m)
	off := -1
	_ = m.Prepare(context.Background(), preview, Selection{Playback: true, Index: &off})
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("reused playback ID retained obsolete preview work")
	}
	waitIdle(t, m)
}

func TestReadyTrackAuthorizationRunsOutsideLockAndAppliesToCachedGrants(t *testing.T) {
	m := newManager(t, Config{})
	in := input()
	var allowed atomic.Bool
	allowed.Store(true)
	in.ValidTrack = func(_ context.Context, track Track) bool {
		_ = m.Snapshot() // Deadlocks if a callback runs while Manager.mu is held.
		return allowed.Load() && track.Index == 0
	}
	ready := m.Prepare(context.Background(), in, selected(0))
	_ = readReady(t, m, in, ready)
	allowed.Store(false)
	if got := m.Prepare(context.Background(), in, Selection{}); len(got) != 0 {
		t.Fatal("revoked track remained in ready projection")
	}
	if _, _, err := m.Open(context.Background(), in.Owner, in.ItemID, ready[0].ID); err == nil {
		t.Fatal("revoked track grant remained readable")
	}
}

// blockedFetch starts a probing job whose first document fetch blocks until
// released, so a second admission has to wait in the queue.
func blockedFetch(t *testing.T, m *Manager, in Input, selection Selection) func() {
	t.Helper()
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	in.Fetch = func(ctx context.Context, _ Track) ([]byte, string, error) {
		once.Do(func() { close(started) })
		select {
		case <-release:
			return []byte(vtt), "vtt", nil
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	go m.Prepare(context.Background(), in, selection)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("blocked fetch never started")
	}
	return func() { close(release) }
}

// Admin reports what preparation actually holds: a job deferred for worker
// capacity is queued rather than idle, a finished artifact counts ready, and
// the deferred job still runs once a worker frees up.
func TestSnapshotReportsQueueAndArtifactTruthfully(t *testing.T) {
	m := newManager(t, Config{Workers: 1, PrepareTimeout: 10 * time.Millisecond})
	first := input()
	release := blockedFetch(t, m, first, selected(0))
	deferred := input()
	deferred.Owner, deferred.PlaybackID, deferred.SourceID, deferred.SourceKey = "b", "b-play", "b-source", "b-key"
	var fetched atomic.Int32
	deferred.Fetch = func(context.Context, Track) ([]byte, string, error) { fetched.Add(1); return []byte(vtt), "vtt", nil }
	if got := m.Prepare(context.Background(), deferred, selected(0)); len(got) != 0 || fetched.Load() != 0 {
		t.Fatalf("deferred job ran while the only worker was busy: %#v", got)
	}
	states := map[string]string{}
	for _, view := range m.Snapshot().Jobs {
		states[view.SourceID] = view.State
	}
	if states[deferred.SourceID] != "queued" || states[first.SourceID] != "preparing" {
		t.Fatalf("job states = %v, want a preparing job and a queued one", states)
	}
	assertPrepared(t, m, deferred.SourceID, 0, 2, "unknown", "")

	// Stopping the queued waiter leaves the queue, records why, and must not
	// refresh the running job, which is unrelated to this stop.
	m.mu.Lock()
	otherAt := m.jobs[hash(first.SourceKey, first.SourceID)].updated
	m.mu.Unlock()
	m.End(deferred.Owner, deferred.PlaybackID)
	m.mu.Lock()
	remaining, running := len(m.queue), m.jobs[hash(first.SourceKey, first.SourceID)].updated
	m.mu.Unlock()
	if remaining != 0 || !running.Equal(otherAt) {
		t.Fatalf("stopped waiter: queued=%d, unrelated timestamp moved=%v", remaining, !running.Equal(otherAt))
	}
	assertPrepared(t, m, deferred.SourceID, 0, 2, "unavailable", reasonViewerLeft)

	// Re-admit the waiter and release the worker: both prepare.
	deferred.PlaybackID = "b-play-2"
	_ = m.Prepare(context.Background(), deferred, selected(0))
	release()
	waitIdle(t, m)
	assertPrepared(t, m, deferred.SourceID, 2, 0, "ready", "")

	// The cache drops one artifact while the job keeps its recorded result: the
	// totals and the track detail both stop calling it prepared.
	m.mu.Lock()
	evicted := m.jobs[hash(first.SourceKey, first.SourceID)].tracks[0].artifact
	m.mu.Unlock()
	if evicted == "" {
		t.Fatal("prepared track recorded no artifact to evict")
	}
	m.store.Delete(evicted)
	assertPrepared(t, m, first.SourceID, 1, 1, "unavailable", reasonCacheUnusable)
	assertPrepared(t, m, deferred.SourceID, 1, 1, "ready", "")
	// A later projection observes the same loss and must keep the cache reason
	// rather than rewriting the track as merely not prepared yet.
	projection := first
	projection.PlaybackID = "projection"
	if got := m.Prepare(context.Background(), projection, Selection{}); len(got) != 0 {
		t.Fatalf("lost artifact was projected: %#v", got)
	}
	assertPrepared(t, m, first.SourceID, 1, 1, "unavailable", reasonCacheUnusable)

	// A retained artifact that stops being current keeps its bytes on disk but is
	// no longer prepared, so only the reason distinguishes it from an eviction.
	m.mu.Lock()
	retained := m.jobs[hash(deferred.SourceKey, deferred.SourceID)].tracks[0]
	file := retained.artifact
	retained.state, retained.reason = phaseUnavailable, reasonSourceChanged
	m.mu.Unlock()
	assertPrepared(t, m, deferred.SourceID, 0, 2, "unavailable", reasonSourceChanged)
	if lease, err := m.store.Open(file); err != nil {
		t.Fatalf("retained artifact is unreadable: %v", err)
	} else {
		_ = lease.Close()
	}
}

// assertPrepared checks one snapshot: the exact totals, and one source's single
// track state and reason, so the counters and the rows cannot drift apart.
func assertPrepared(t *testing.T, m *Manager, sourceID string, ready, pending int, state, reason string) {
	t.Helper()
	s := m.Snapshot()
	if s.ReadyTracks != ready || s.PendingTracks != pending {
		t.Fatalf("pending=%d ready=%d, want pending=%d ready=%d", s.PendingTracks, s.ReadyTracks, pending, ready)
	}
	for _, job := range s.Jobs {
		if job.SourceID != sourceID {
			continue
		}
		if len(job.Tracks) != 1 || job.Tracks[0].State != state || job.Tracks[0].Reason != reason {
			t.Fatalf("%s tracks = %+v, want one %q/%q", sourceID, job.Tracks, state, reason)
		}
		return
	}
	t.Fatalf("%s is missing from the snapshot", sourceID)
}

// A ready-only projection must neither displace a preparation owner nor demote
// an active playback admission to passive, which would stop dispatch, the dirty
// requeue and End from treating real playback as preparation work. A peer that
// does project keeps its own grant, and a stop releases only its own.
func TestReadyOnlyProjectionKeepsTheOwnerAndThePlaybackAdmission(t *testing.T) {
	m := newManager(t, Config{PrepareTimeout: 10 * time.Millisecond})
	index := 0
	release := blockedFetch(t, m, input(), Selection{Playback: true, Probe: true, Index: &index})
	in := input()
	if got := m.Prepare(context.Background(), in, Selection{}); len(got) != 0 {
		t.Fatalf("ready-only projection returned %#v", got)
	}
	m.mu.Lock()
	j := m.jobs[hash(in.SourceKey, in.SourceID)]
	v := j.viewers[viewerKey(in.Owner, in.PlaybackID)]
	admission := hasAdmissionLocked(j)
	worker, ok := m.inputLocked(j, 0, false)
	m.mu.Unlock()
	if v == nil || v.passive || !v.playback || !admission {
		t.Fatalf("playback admission became passive: %+v admits=%v", v, admission)
	}
	if !ok || !hasTrack(worker, 0) {
		t.Fatalf("worker input came from an input without the track: %+v", worker)
	}
	release()
	waitIdle(t, m)
	// A different viewer holds an independent lease, and a stop releases only
	// the stopping viewer's own grant.
	peer := in
	peer.Owner, peer.PlaybackID = "peer", "peer-play"
	peerReady := m.Prepare(context.Background(), peer, Selection{})
	if len(peerReady) != 1 {
		t.Fatalf("peer did not project the prepared artifact: %#v", m.Snapshot())
	}
	grants := m.Snapshot().Grants
	m.End(in.Owner, in.PlaybackID)
	if left := m.Snapshot().Grants; left != grants-1 {
		t.Fatalf("stop released %d grants, want one: %d -> %d", grants-left, grants, left)
	}
	if body := readReady(t, m, peer, peerReady); body != vtt {
		t.Fatalf("peer lost its artifact with the owner's stop: %q", body)
	}
	m.End(peer.Owner, peer.PlaybackID)
	if left := m.Snapshot().Grants; left != 0 {
		t.Fatalf("peer stop left %d grants", left)
	}
}

// Off retires the obsolete preview but a peer already admitted with Probe=true
// and no explicit selection still gets its own document prepared.
func TestOffKeepsPeerProbeWithoutSelection(t *testing.T) {
	m := newManager(t, Config{PrepareTimeout: 10 * time.Millisecond})
	preview := input()
	preview.PlaybackID = "preview:item"
	release := blockedFetch(t, m, preview, Selection{Probe: true})
	// The peer joins the same source without selecting a track.
	peer := preview
	peer.Owner, peer.PlaybackID = "peer", "peer-play"
	if got := m.Prepare(context.Background(), peer, Selection{Probe: true}); len(got) != 0 {
		t.Fatalf("peer probe returned %#v while the only worker was busy", got)
	}
	m.mu.Lock()
	admitted := m.jobs[hash(preview.SourceKey, preview.SourceID)].viewers[viewerKey(peer.Owner, peer.PlaybackID)]
	m.mu.Unlock()
	if admitted == nil || admitted.passive {
		t.Fatalf("peer admission = %+v, want an active admission", admitted)
	}
	off := -1
	actual := preview
	actual.PlaybackID = "actual-play"
	_ = m.Prepare(context.Background(), actual, Selection{Playback: true, Index: &off})
	// Releasing the preview's fetch lets the worker continue; the peer's own
	// document must still be prepared, which a canceled run cannot do.
	release()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if ready := m.Prepare(context.Background(), peer, Selection{}); len(ready) == 1 {
			if body := readReady(t, m, peer, ready); body != vtt {
				t.Fatalf("peer caption = %q", body)
			}
			m.End(peer.Owner, peer.PlaybackID)
			return
		}
	}
	t.Fatalf("Off canceled the peer's independent probe: %#v", m.Snapshot())
}

// A track selected while a fetch is running is retried by a follow-up that
// waits behind a peer already in the queue, even when the running fetch returns
// a retryable failure.
func TestLateSelectionSurvivesRetryableFailureBehindQueuedPeer(t *testing.T) {
	m := newManager(t, Config{Workers: 1, PrepareTimeout: 10 * time.Millisecond})
	first := input()
	firstAttempt := make(chan struct{})
	release := make(chan struct{})
	var order []string
	var mu sync.Mutex
	var attempts atomic.Int32
	first.Fetch = func(ctx context.Context, _ Track) ([]byte, string, error) {
		n := attempts.Add(1)
		mu.Lock()
		order = append(order, "first")
		mu.Unlock()
		if n == 1 {
			close(firstAttempt)
			<-release
			return nil, "", ErrUnavailable
		}
		return []byte(vtt), "vtt", nil
	}
	go m.Prepare(context.Background(), first, selected(0))
	<-firstAttempt
	// A peer queues behind the busy worker.
	peer := input()
	peer.Owner, peer.PlaybackID, peer.SourceID, peer.SourceKey = "peer", "peer-play", "peer-source", "peer-key"
	peer.Fetch = func(context.Context, Track) ([]byte, string, error) {
		mu.Lock()
		order = append(order, "peer")
		mu.Unlock()
		return []byte(vtt), "vtt", nil
	}
	if got := m.Prepare(context.Background(), peer, selected(0)); len(got) != 0 {
		t.Fatalf("peer ran without a worker: %#v", got)
	}
	// The owner opens a second playback and selects the track while the first
	// playback's failing fetch is in flight: that is fresh demand for the source.
	late := first
	late.PlaybackID = "late-play"
	if got := m.Prepare(context.Background(), late, selected(0)); len(got) != 0 {
		t.Fatalf("late selection returned %#v", got)
	}
	m.mu.Lock()
	queued := len(m.queue)
	m.mu.Unlock()
	if queued != 1 {
		t.Fatalf("queue holds %d jobs, want the peer", queued)
	}
	close(release)
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if !m.HasActiveWork() {
			if s := m.Snapshot(); len(s.Jobs) > 0 && s.Jobs[0].Tracks[0].State == "ready" {
				break
			}
		}
	}
	mu.Lock()
	got := append([]string(nil), order...)
	mu.Unlock()
	if len(got) != 3 || got[0] != "first" || got[1] != "peer" || got[2] != "first" {
		t.Fatalf("order = %v, want the peer between the first pass and its retry", got)
	}
	// Both sources ended prepared: the retry was not dropped by the failure.
	for _, view := range m.Snapshot().Jobs {
		if len(view.Tracks) != 1 || view.Tracks[0].State != "ready" {
			t.Fatalf("job %s = %+v, want one ready track", view.SourceID, view.Tracks)
		}
	}
}

// A selection made while the viewer's own fetch is running must retry that
// track after a retryable failure, instead of waiting out the retry delay.
func TestSelectionRetriesAfterItsOwnRetryableFailure(t *testing.T) {
	m := newManager(t, Config{Workers: 1, PrepareTimeout: 10 * time.Millisecond})
	in := input()
	in.Tracks = append(in.Tracks, Track{Index: 1, Codec: "subrip", Language: "chi"})
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var attempts atomic.Int32
	in.Fetch = func(_ context.Context, track Track) ([]byte, string, error) {
		if track.Index != 0 {
			return []byte(vtt), "vtt", nil
		}
		if attempts.Add(1) == 1 {
			once.Do(func() { close(started) })
			<-release
			return nil, "", ErrUnavailable
		}
		return []byte(vtt), "vtt", nil
	}
	go m.Prepare(context.Background(), in, selected(0))
	<-started
	// The viewer selects another track and then this one again while the failing
	// fetch is still running.
	one := 1
	_ = m.Prepare(context.Background(), in, Selection{Playback: true, Probe: true, Index: &one})
	zero := 0
	_ = m.Prepare(context.Background(), in, Selection{Playback: true, Probe: true, Index: &zero})
	close(release)
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if !m.HasActiveWork() {
			if view := m.Snapshot().Jobs[0].Tracks[0]; view.State == "ready" {
				return
			}
		}
	}
	t.Fatalf("selection did not retry after its own failure: %#v", m.Snapshot().Jobs[0].Tracks)
}

// The last admission leaving keeps completed results and cancels only unfinished
// work, so an established failure keeps its own reason instead of becoming a
// viewer-left cancellation.
func TestStopKeepsCompletedAndFailedResults(t *testing.T) {
	m := newManager(t, Config{})
	in := input()
	in.Tracks = append(in.Tracks, Track{Index: 1, Codec: "subrip", Language: "chi"})
	in.Fetch = func(_ context.Context, track Track) ([]byte, string, error) {
		if track.Index == 0 {
			return []byte(vtt), "vtt", nil
		}
		return nil, "", ErrUnavailable
	}
	_ = m.Prepare(context.Background(), in, selected(0))
	waitIdle(t, m)
	m.End(in.Owner, in.PlaybackID)
	states := map[int]TrackView{}
	for _, track := range m.Snapshot().Jobs[0].Tracks {
		states[track.Index] = track
	}
	if states[0].State != "ready" {
		t.Fatalf("completed result was dropped on stop: %#v", states[0])
	}
	if states[1].Reason == reasonViewerLeft {
		t.Fatalf("established failure became a cancellation: %#v", states[1])
	}
}

// A fetch that is still in flight when its last owner stops or disconnects is
// not an upstream observation. The canceled error or publish it returns must
// keep the release's viewer-left outcome instead of rewriting the reason, also
// while an independent passive lease remains registered on the job.
func TestCanceledFetchKeepsViewerLeftOutcome(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		disconnect, data, lease bool
	}{
		{name: "stop keeps viewer left", lease: true},
		{name: "stop cancels publish", data: true, lease: true},
		{name: "disconnect keeps viewer left", disconnect: true},
		{name: "disconnect cancels publish", disconnect: true, data: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newManager(t, Config{PrepareTimeout: 10 * time.Millisecond})
			in := input()
			started, stopped := make(chan struct{}), make(chan struct{})
			var once, stopOnce sync.Once
			in.Fetch = func(ctx context.Context, _ Track) ([]byte, string, error) {
				once.Do(func() { close(started) })
				<-ctx.Done()
				stopOnce.Do(func() { close(stopped) })
				if tc.data {
					return []byte(vtt), "vtt", nil
				}
				return nil, "", ctx.Err()
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() { defer close(done); m.Prepare(ctx, in, selected(0)) }()
			<-started
			viewers := 0
			if tc.lease {
				lease := in
				lease.Owner, lease.PlaybackID = "lease", "lease-play"
				if got := m.Prepare(context.Background(), lease, Selection{}); len(got) != 0 {
					t.Fatalf("passive lease projected %#v", got)
				}
				viewers = 1
			}
			if tc.disconnect {
				cancel()
			} else {
				m.End(in.Owner, in.PlaybackID)
			}
			<-stopped
			<-done
			waitSettled(t, m, hash(in.SourceKey, in.SourceID))
			job := m.Snapshot().Jobs[0]
			if job.Viewers != viewers {
				t.Fatalf("viewers = %d, want %d: %+v", job.Viewers, viewers, job)
			}
			if len(job.Tracks) != 1 || job.Tracks[0].State != "unavailable" || job.Tracks[0].Reason != reasonViewerLeft {
				t.Fatalf("canceled fetch wrote %+v, want the release's viewer-left outcome", job.Tracks)
			}
		})
	}
}

// waitSettled waits for one job's run to finish its own bookkeeping so a
// serialized state read cannot race the worker that just left its fetch.
func waitSettled(t *testing.T, m *Manager, key string) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		m.mu.Lock()
		j := m.jobs[key]
		running := j != nil && j.running
		m.mu.Unlock()
		if !running {
			return
		}
	}
	t.Fatal("worker did not settle")
}

// A scoped authority without a track callback must not disable delivery-policy
// enforcement, and an authority cannot admit a projection whose input carries no
// fresh callback at all.
func TestScopedAuthorityNeverBypassesDeliveryPolicy(t *testing.T) {
	m := newManager(t, Config{})
	in := input()
	var allowed atomic.Bool
	allowed.Store(true)
	var checks atomic.Int32
	in.ValidTrack = func(context.Context, Track) bool { checks.Add(1); return allowed.Load() }
	ready := m.Prepare(context.Background(), in, selected(0))
	_ = readReady(t, m, in, ready)
	waitIdle(t, m)
	denyTrack := &Authority{Valid: func(context.Context) bool { return true }}
	allowed.Store(false)
	if got := m.Prepare(context.Background(), in, Selection{Authority: denyTrack}); len(got) != 0 {
		t.Fatalf("authority without a track callback bypassed policy: %#v", got)
	}
	if checks.Load() == 0 {
		t.Fatal("the input's own track policy was never consulted")
	}
	// A cold scoped denial admits no work at all: no job, no worker, no fetch.
	denied := input()
	denied.SourceID, denied.SourceKey = "denied-source", "denied-key"
	var deniedCalls atomic.Int32
	denied.Fetch = func(context.Context, Track) ([]byte, string, error) {
		deniedCalls.Add(1)
		return []byte(vtt), "vtt", nil
	}
	denyAll := &Authority{Valid: func(context.Context) bool { return false }, ValidTrack: func(context.Context, Track) bool { return true }}
	if got := m.Prepare(context.Background(), denied, Selection{Probe: true, Authority: denyAll}); got != nil {
		t.Fatalf("cold scoped denial projected %#v", got)
	}
	if _, ok := m.jobs[hash(denied.SourceKey, denied.SourceID)]; ok || deniedCalls.Load() != 0 {
		t.Fatalf("cold scoped denial admitted work: %d fetches", deniedCalls.Load())
	}
	// An authority that admits still needs the input's fresh worker callback.
	noWorker := input()
	noWorker.Valid = nil
	allow := &Authority{Valid: func(context.Context) bool { return true }, ValidTrack: func(context.Context, Track) bool { return true }}
	if got := m.Prepare(context.Background(), noWorker, Selection{Probe: true, Authority: allow}); len(got) != 0 {
		t.Fatalf("authority admitted an input with no fresh callback: %#v", got)
	}
}

// A track whose owner has gone is skipped so a later track with its own
// eligible owner is still prepared. Without the skip the pass ends at the
// ownerless track and the peer's track only completes on a later re-dispatch.
func TestOwnerlessTrackIsSkippedForLaterOwners(t *testing.T) {
	m := newManager(t, Config{Workers: 1, PrepareTimeout: 10 * time.Millisecond})
	owner := input()
	owner.Tracks = []Track{{Index: 0, Codec: "subrip", Language: "eng"}}
	peer := input()
	peer.Owner, peer.PlaybackID = "peer", "peer-play"
	peer.Tracks = []Track{{Index: 1, Codec: "subrip", Language: "chi"}}
	block := make(chan struct{})
	var once sync.Once
	owner.Fetch = func(ctx context.Context, _ Track) ([]byte, string, error) {
		once.Do(func() { close(block) })
		<-ctx.Done()
		return nil, "", ctx.Err()
	}
	go m.Prepare(context.Background(), owner, selected(0))
	<-block
	// The peer joins the same job with a divergent track list and queues behind.
	if got := m.Prepare(context.Background(), peer, selected(1)); len(got) != 0 {
		t.Fatalf("peer ran without a worker: %#v", got)
	}
	// The owner leaves: track 0 loses its only eligible owner while track 1 keeps
	// one. The follow-up must skip track 0 and still prepare track 1.
	m.End(owner.Owner, owner.PlaybackID)
	// Wait for the single pass that follows the stop: track 0 is skipped and
	// track 1 is prepared within it, so no extra request is needed.
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		m.mu.Lock()
		j := m.jobs[hash(owner.SourceKey, owner.SourceID)]
		ready := j.tracks[1].state == phaseReady && j.tracks[0].state != phaseProbing && !j.running
		m.mu.Unlock()
		if ready {
			break
		}
	}
	states := map[int]TrackView{}
	for _, track := range m.Snapshot().Jobs[0].Tracks {
		states[track.Index] = track
	}
	if states[1].State != "ready" {
		t.Fatalf("the later owner's track was not prepared: %#v", states)
	}
	if body := readReady(t, m, peer, m.Prepare(context.Background(), peer, Selection{})); body != vtt {
		t.Fatalf("peer caption = %q", body)
	}
}

// An ownerless track that sorts before a peer's eligible track must not end the
// pass: the peer's own track is still prepared in that same run.
func TestOwnerlessTrackBeforeOwnedPeerInOnePass(t *testing.T) {
	m := newManager(t, Config{Workers: 1, PrepareTimeout: 10 * time.Millisecond})
	// Another source holds the only worker, so the target job cannot start
	// before its first owner has gone.
	release := blockedFetch(t, m, blockingInput("busy"), selected(0))
	owner := input()
	owner.Tracks = []Track{
		{Index: 0, Codec: "subrip", External: true, Language: "eng"},
		{Index: 1, Codec: "subrip", Language: "chi"},
	}
	if got := m.Prepare(context.Background(), owner, Selection{Probe: true}); len(got) != 0 {
		t.Fatalf("owner prepared behind a busy worker: %#v", got)
	}
	// The peer carries only the second track and joins while the owner is still
	// admitted, so the owner's departure leaves a job that still has an owner.
	peer := owner
	peer.Owner, peer.PlaybackID = "peer", "peer-play"
	peer.Tracks = []Track{owner.Tracks[1]}
	var stale atomic.Int32
	peer.Fetch = func(_ context.Context, track Track) ([]byte, string, error) {
		if track.Index != 1 {
			stale.Add(1)
		}
		return []byte(vtt), "vtt", nil
	}
	if got := m.Prepare(context.Background(), peer, Selection{Probe: true}); len(got) != 0 {
		t.Fatalf("peer prepared behind a busy worker: %#v", got)
	}
	m.End(owner.Owner, owner.PlaybackID)
	if stale.Load() != 0 {
		t.Fatal("work ran for the departed owner")
	}
	release()
	waitIdle(t, m)
	states := map[int]TrackView{}
	for _, job := range m.Snapshot().Jobs {
		if job.SourceID == owner.SourceID {
			for _, track := range job.Tracks {
				states[track.Index] = track
			}
		}
	}
	// The external track sorts first and has no eligible owner; the peer's track
	// must still be prepared by the same pass.
	if states[0].State != "unknown" || states[1].State != "ready" || stale.Load() != 0 {
		t.Fatalf("ownerless track ended the pass: %#v", states)
	}
	if body := readReady(t, m, peer, m.Prepare(context.Background(), peer, Selection{})); body != vtt {
		t.Fatalf("peer caption = %q", body)
	}
}

// The adopting Off playback is not its own peer: with no independent viewer the
// retired preview is cancelled, and with one the run survives.
func TestOffRetiresQueuedPreviewBeforeDispatch(t *testing.T) {
	m := newManager(t, Config{Workers: 1, PrepareTimeout: 10 * time.Millisecond})
	release := blockedFetch(t, m, input(), selected(0))
	preview := input()
	preview.SourceID, preview.PlaybackID = "queued", "preview:queued"
	var calls atomic.Int32
	preview.Fetch = func(context.Context, Track) ([]byte, string, error) {
		calls.Add(1)
		return []byte(vtt), "vtt", nil
	}
	m.Prepare(t.Context(), preview, Selection{Probe: true})
	actual := preview
	actual.PlaybackID = "actual"
	m.Prepare(t.Context(), actual, selected(-1))
	assertPrepared(t, m, preview.SourceID, 0, 2, "unavailable", reasonViewerLeft)
	release()
	waitIdle(t, m)
	if calls.Load() != 0 {
		t.Fatal("a retired preview started after the worker became free")
	}
}

func TestOffIsNotItsOwnPeer(t *testing.T) {
	for _, withPeer := range []bool{false, true} {
		t.Run(map[bool]string{false: "no peer", true: "independent peer"}[withPeer], func(t *testing.T) {
			m := newManager(t, Config{PrepareTimeout: 10 * time.Millisecond})
			preview := input()
			preview.PlaybackID = "preview:item"
			stopped := make(chan struct{})
			var once sync.Once
			started := make(chan struct{})
			release := make(chan struct{})
			preview.Fetch = func(ctx context.Context, _ Track) ([]byte, string, error) {
				once.Do(func() { close(started) })
				select {
				case <-release:
					return []byte(vtt), "vtt", nil
				case <-ctx.Done():
					close(stopped)
					return nil, "", ctx.Err()
				}
			}
			go m.Prepare(context.Background(), preview, Selection{Probe: true})
			<-started
			peer := preview
			peer.Owner, peer.PlaybackID = "peer", "peer-play"
			if withPeer {
				if got := m.Prepare(context.Background(), peer, Selection{Probe: true}); len(got) != 0 {
					t.Fatalf("peer ran without a worker: %#v", got)
				}
			}
			// The gateway negotiates PlaybackInfo with Probe=true; Off is index -1.
			off := -1
			actual := preview
			actual.PlaybackID = "actual-play"
			_ = m.Prepare(context.Background(), actual, Selection{Playback: true, Probe: true, Index: &off})
			if !withPeer {
				select {
				case <-stopped:
				case <-time.After(time.Second):
					t.Fatal("Off kept its own retired preview alive")
				}
			} else {
				select {
				case <-stopped:
					t.Fatal("Off canceled an independent peer")
				default:
				}
			}
			close(release)
			waitIdle(t, m)
			if withPeer {
				// The same run finished the peer's document while the gateway flags
				// kept it alive; the adopting Off playback cannot be its own peer.
				if body := readReady(t, m, peer, m.Prepare(context.Background(), peer, Selection{})); body != vtt {
					t.Fatalf("peer caption = %q", body)
				}
			}
		})
	}
}

// A stop and a request cancellation both settle through the same ownership-aware
// path: established outcomes survive, an independent admission keeps working,
// and a disconnected queued request leaves no queued entry behind.
func TestCancellationSettlesByOwnership(t *testing.T) {
	m := newManager(t, Config{Workers: 1, PrepareTimeout: time.Second})
	owner := input()
	owner.Tracks = []Track{{Index: 0, Codec: "subrip", Language: "eng"}, {Index: 1, Codec: "subrip", Language: "chi"}}
	owner.Fetch = func(_ context.Context, track Track) ([]byte, string, error) {
		if track.Index == 0 {
			return []byte(vtt), "vtt", nil
		}
		return nil, "", ErrUnavailable
	}
	_ = m.Prepare(context.Background(), owner, selected(0))
	waitIdle(t, m)
	// A passive projection of another viewer is a lease, not an admission.
	passive := owner
	passive.Owner, passive.PlaybackID = "passive", "passive-play"
	_ = m.Prepare(context.Background(), passive, Selection{})
	tracks := map[int]TrackView{}
	for _, track := range m.Snapshot().Jobs[0].Tracks {
		tracks[track.Index] = track
	}
	if tracks[0].State != "ready" || tracks[1].Reason != "upstream_unavailable" {
		t.Fatalf("fixture did not establish both outcomes: %#v", tracks)
	}
	m.End(owner.Owner, owner.PlaybackID)
	tracks = map[int]TrackView{}
	for _, track := range m.Snapshot().Jobs[0].Tracks {
		tracks[track.Index] = track
	}
	if tracks[0].State != "ready" {
		t.Fatalf("stop dropped the completed result: %#v", tracks[0])
	}
	if tracks[1].Reason == reasonViewerLeft {
		t.Fatalf("stop overwrote an established failure: %#v", tracks[1])
	}
	// The passive projection is an independent lease: it outlives the owner's
	// stop without becoming preparation ownership again.
	m.mu.Lock()
	pj := m.jobs[hash(owner.SourceKey, owner.SourceID)]
	lease, admitted := pj.viewers[viewerKey(passive.Owner, passive.PlaybackID)], hasAdmissionLocked(pj)
	m.mu.Unlock()
	if lease == nil || !lease.passive || admitted {
		t.Fatalf("owner stop dropped the independent passive lease: viewer=%+v admits=%v", lease, admitted)
	}
	// A queued request that disconnects while the only worker is blocked retires
	// its entry immediately: no dispatch, no fetch, and a viewer-left outcome.
	release := blockedFetch(t, m, blockingInput("blocked"), selected(0))
	queued := blockingInput("queued")
	var queuedFetches atomic.Int32
	queued.Fetch = func(context.Context, Track) ([]byte, string, error) {
		queuedFetches.Add(1)
		return []byte(vtt), "vtt", nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.Prepare(ctx, queued, selected(0)) }()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if m.jobState(queued.SourceID) == "queued" {
			break
		}
	}
	if state := m.jobState(queued.SourceID); state != "queued" {
		t.Fatalf("request never queued: %q", state)
	}
	cancel()
	<-done
	// The disconnect is honored while the worker that blocks the queue stays
	// blocked: the entry is already gone instead of waiting for a free worker.
	if n := m.queueLen(); n != 0 {
		t.Fatalf("a disconnected request left %d queue entries while the worker stayed busy", n)
	}
	if state := m.jobState(queued.SourceID); state != "idle" {
		t.Fatalf("a disconnected queued request is %q", state)
	}
	for _, job := range m.Snapshot().Jobs {
		if job.SourceID != queued.SourceID {
			continue
		}
		if job.Viewers != 0 || len(job.Tracks) != 1 || job.Tracks[0].State != "unavailable" || job.Tracks[0].Reason != reasonViewerLeft {
			t.Fatalf("disconnected queued job = %+v, want no viewers and one viewer-left track", job)
		}
	}
	if queuedFetches.Load() != 0 {
		t.Fatalf("a disconnected queued request fetched %d documents", queuedFetches.Load())
	}
	// Freeing the worker then dispatches nothing for that request.
	release()
	waitIdle(t, m)
	if n := m.queueLen(); n != 0 {
		t.Fatalf("a disconnected request left %d queue entries after the worker moved", n)
	}
	if state := m.jobState(queued.SourceID); state == "queued" || state == "preparing" {
		t.Fatalf("a disconnected request stayed %q", state)
	}
	if queuedFetches.Load() != 0 {
		t.Fatalf("a disconnected queued request fetched after the worker moved: %d", queuedFetches.Load())
	}
}

// blockingInput is a distinct source whose fetch blocks until released.
func blockingInput(source string) Input {
	in := input()
	in.Owner, in.PlaybackID = source, source+"-play"
	in.SourceID, in.SourceKey = source+"-source", source+"-key"
	return in
}

// jobState reports one source's serialized job state.
func (m *Manager) jobState(sourceID string) string {
	for _, view := range m.Snapshot().Jobs {
		if view.SourceID == sourceID {
			return view.State
		}
	}
	return ""
}

// queueLen reports how many jobs are waiting for a worker.
func (m *Manager) queueLen() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.queue)
}

// A warm no-wait projection takes the scoped admission decision once, and an
// input track denial survives a scoped callback that allows the same track.
func TestScopedDecisionCountedOnceAndCannotWiden(t *testing.T) {
	m := newManager(t, Config{})
	in := input()
	var scoped atomic.Int32
	in.ValidTrack = func(context.Context, Track) bool { return true }
	ready := m.Prepare(context.Background(), in, selected(0))
	_ = readReady(t, m, in, ready)
	waitIdle(t, m)
	allow := &Authority{
		Valid:      func(context.Context) bool { scoped.Add(1); return true },
		ValidTrack: func(context.Context, Track) bool { return true },
	}
	if got := m.Prepare(context.Background(), in, Selection{Authority: allow}); len(got) != 1 {
		t.Fatalf("warm projection = %#v", got)
	}
	if n := scoped.Load(); n != 1 {
		t.Fatalf("a warm no-wait projection asked the scoped decision %d times", n)
	}
	// The input's own denial still wins over a scoped allowance.
	deny := in
	deny.PlaybackID = "denied"
	deny.ValidTrack = func(context.Context, Track) bool { return false }
	if got := m.Prepare(context.Background(), deny, Selection{Authority: allow}); len(got) != 0 {
		t.Fatalf("scoped allowance overturned the input denial: %#v", got)
	}
}
