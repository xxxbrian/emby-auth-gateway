package transcode

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func testMedia() MediaSource {
	return MediaSource{ID: "source", Container: "mkv", Size: 100_000_000, Bitrate: 4_000_000, RunTimeTicks: 40 * TicksPerSecond, MediaStreams: []Stream{{Index: 0, Type: "Video", Codec: "h264", Profile: "High", Width: 1920, Height: 1080, BitDepth: 8, Level: 41}, {Index: 1, Type: "Audio", Codec: "eac3", Channels: 6, BitRate: 640000, SampleRate: 48000}}}
}
func testProfile(channels string) Profile {
	return Profile{DirectPlayProfiles: []FormatProfile{{Type: "Video", Container: "mkv,mp4", VideoCodec: "h264,hevc", AudioCodec: "aac"}}, TranscodingProfiles: []FormatProfile{{Type: "Video", Container: "m4s,ts", Protocol: "hls", VideoCodec: "h264,hevc", AudioCodec: "aac", MaxAudioChannels: channels}}}
}
func TestChooseAudioCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name             string
		source           func(*MediaSource)
		request          func(*Request)
		channels         int
		direct, rejected bool
	}{
		{name: "stereo", channels: 2},
		{name: "known stream bitrates", channels: 2, source: func(s *MediaSource) { s.Bitrate = 0; s.MediaStreams[0].BitRate = 3_000_000 }},
		{name: "surround", request: func(r *Request) { r.Profile = testProfile("6") }, channels: 6},
		{name: "explicit stereo", request: func(r *Request) { r.Profile = testProfile("6"); r.MaxAudioChannels = 2 }, channels: 2},
		{name: "compatible original", source: func(s *MediaSource) { s.MediaStreams[1].Codec = "aac" }, direct: true},
		{name: "unsupported video", source: func(s *MediaSource) { s.MediaStreams[0].Codec = "mpeg2video" }, rejected: true},
		{name: "video profile constraint", rejected: true, request: func(r *Request) {
			r.Profile.CodecProfiles = []CodecProfile{{Type: "Video", Codec: "h264", Conditions: []Condition{{Property: "Width", Condition: "LessThanEqual", Value: "1280", IsRequired: true}}}}
		}},
		{name: "bandwidth keeps audio-only copy", request: func(r *Request) { r.MaxStreamingBitrate = 1_000_000 }, channels: 2},
		{name: "client refuses aac", request: func(r *Request) { r.Profile.TranscodingProfiles[0].AudioCodec = "opus" }, rejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testMedia()
			r := Request{Profile: testProfile("2")}
			if tc.source != nil {
				tc.source(&s)
			}
			if tc.request != nil {
				tc.request(&r)
			}
			plan, err := Choose(s, r)
			if tc.rejected {
				if !errors.Is(err, ErrUnsupported) {
					t.Fatalf("got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.direct {
				if plan != nil {
					t.Fatal("compatible original was converted")
				}
				return
			}
			if plan == nil || plan.AudioCodec != "aac" || plan.AudioChannels != tc.channels {
				t.Fatalf("unexpected plan %+v", plan)
			}
		})
	}
}

func TestChooseCopiesHEVCOnlyWhenTheProfileDecodesIt(t *testing.T) {
	// Emby's HLS transcoding list names codecs the server would encode, so HEVC decode support appears in DirectPlay codecs, the HLS list itself, or a CodecProfile.
	h264Only := func(p *Profile) {
		p.DirectPlayProfiles[0].VideoCodec = "h264,av1"
		p.TranscodingProfiles[0].VideoCodec = "h264,av1"
	}
	videoProfile := func(base func(*Profile), kind, codec string) func(*Profile) {
		return func(p *Profile) { base(p); p.CodecProfiles = []CodecProfile{{Type: kind, Codec: codec}} }
	}
	hlsList := func(p *Profile) {
		p.DirectPlayProfiles[0].VideoCodec = "h264,av1"
		p.TranscodingProfiles[0].VideoCodec = "h264,hevc"
	}
	emptyEntry := func(p *Profile) {
		h264Only(p)
		p.TranscodingProfiles = append(p.TranscodingProfiles, FormatProfile{Type: "Video", Context: "static"})
	}
	// Wildcard-empty codec lists constrain nothing when applied, but they
	// declare no decode capability either.
	for _, tc := range []struct {
		name     string
		declared bool
		profile  func(*Profile)
	}{
		{"hevc absent everywhere", false, h264Only},
		{"hevc in direct play", true, func(p *Profile) { p.DirectPlayProfiles[0].VideoCodec = "h264,hevc" }},
		{"hevc in the hls list", true, hlsList},
		{"hevc in a codec profile", true, videoProfile(h264Only, "Video", "hevc")},
		{"hevc only in an audio profile", false, videoProfile(h264Only, "VideoAudio", "hevc")},
		{"empty codec in a video constraint", false, videoProfile(h264Only, "Video", "")},
		{"empty codec in a transcoding entry", false, emptyEntry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := testMedia()
			source.MediaStreams[0].Codec = "hevc"
			source.Bitrate = 12_573_135
			profile := testProfile("2")
			tc.profile(&profile)
			plan, err := Choose(source, Request{Profile: profile, MaxStreamingBitrate: 7_000_000})
			if !tc.declared {
				if !errors.Is(err, ErrUnsupported) {
					t.Fatalf("HEVC copy offered to a client without HEVC decode support: plan %+v, err %v", plan, err)
				}
				return
			}
			if err != nil || plan == nil || plan.AudioCodec != "aac" || plan.AudioChannels != 2 || plan.Video.Codec != "hevc" {
				t.Fatalf("expected audio-only HEVC copy plan, got %+v, %v", plan, err)
			}
		})
	}
}

func TestChooseNormalizesCodecCaseAtTheNegotiationBoundary(t *testing.T) {
	source := testMedia()
	source.MediaStreams[0].Codec = "H264"
	source.MediaStreams[1].Codec = "EAC3"
	plan, err := Choose(source, Request{Profile: testProfile("2")})
	// Worker packaging and decoder lookup compare these names verbatim.
	if err != nil || plan == nil || plan.AudioCodec != "aac" || plan.Video.Codec != "h264" || plan.Audio.Codec != "eac3" {
		t.Fatalf("plan carries wire codec spellings: %+v, %v", plan, err)
	}
	// A compatible-but-limited client still remuxes: the copy path carries the wire codec verbatim until it reaches the boundary normalization.
	copyable := testMedia()
	copyable.MediaStreams[1].Codec = "DTS"
	copyable.MediaStreams[1].Channels = 2
	request := Request{Profile: testProfile("2")}
	request.Profile.TranscodingProfiles[0].AudioCodec = "aac,dts"
	plan, err = Choose(copyable, request)
	if err != nil || plan == nil || plan.AudioCodec != "copy" || plan.Audio.Codec != "dts" {
		t.Fatalf("copy plan carries wire codec spellings: %+v, %v", plan, err)
	}
}

type sectionCloser struct {
	io.Reader
	io.Closer
}

func fileSource(t *testing.T, path string, container string, duration int64) Source {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	media := testMedia()
	media.Container, media.Size, media.RunTimeTicks = container, st.Size(), duration
	return Source{Media: media, Open: func(ctx context.Context, offset, length int64) (io.ReadCloser, context.Context, error) {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		f, err := os.Open(path)
		if err != nil {
			return nil, nil, err
		}
		return sectionCloser{io.NewSectionReader(f, offset, length), f}, ctx, nil
	}}
}
func ffmpegFixture(t *testing.T, container string) string {
	t.Helper()
	return ffmpegMake(t, container, "-t", "40", "-c:v", "libx264", "-preset", "ultrafast", "-threads:v", "1", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0", "-c:a", "eac3", "-ac", "6", "-b:a", "384k")
}

func ffmpegMake(t *testing.T, container string, args ...string) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		if os.Getenv("GATEWAY_REQUIRE_FFMPEG_TESTS") == "1" {
			t.Fatal(err)
		}
		t.Skip("ffmpeg is unavailable")
	}
	path := filepath.Join(t.TempDir(), "fixture."+container)
	command := append([]string{"-v", "error", "-nostdin", "-f", "lavfi", "-i", "testsrc2=size=64x64:rate=24", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000"}, append(args, path)...)
	if out, err := exec.Command("ffmpeg", command...).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, out)
	}
	return path
}

// keepOnlyTheFirstCuePoint rewrites every CuePoint after the first inside the Cues element as a same-length EBML Void,
// leaving a legal sparse index whose single keyframe opens one segment for the whole file (RFC 9559 section 22.1).
func keepOnlyTheFirstCuePoint(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	stripped := 0
	for search := 0; stripped == 0; {
		hit := bytes.Index(data[search:], []byte{0x1c, 0x53, 0xbb, 0x6b})
		if hit < 0 {
			t.Fatal("no Cues element found in fixture")
		}
		at := search + hit
		search = at + 1
		size, sw, err := ebmlVint(data[at+4:], false)
		if err != nil {
			continue
		}
		pos, end := at+4+sw, at+4+sw+int(size)
		if end > len(data) {
			continue
		}
		points := 0
		for scan := pos; scan+4 <= end; {
			id, iw, err1 := ebmlVint(data[scan:end], true)
			csize, cw, err2 := ebmlVint(data[scan+iw:end], false)
			if err1 != nil || err2 != nil || scan+iw+cw+int(csize) > end || id != 0xbb {
				break
			}
			points++
			if points > 1 {
				// A Void id is one byte wherever this one was, so the rewrite keeps the element length byte-for-byte.
				data[scan] = 0xec
				stripped++
			}
			scan += iw + cw + int(csize)
		}
		if points < 4 || pos+int(size) != end {
			stripped = 0
		}
	}
	if stripped < 2 {
		t.Fatalf("stripped %d cue points, want several", stripped)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestLongSegmentCommitsEveryFragment converts one sparse-cued segment whose single video key opens tens of thousands of
// copied all-keyframe fragments. Packaging must commit the whole segment no matter how many fragments it carries.
func TestLongSegmentCommitsEveryFragment(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		if os.Getenv("GATEWAY_REQUIRE_FFMPEG_TESTS") == "1" {
			t.Fatal(err)
		}
		t.Skip("ffmpeg is unavailable")
	}
	path := filepath.Join(t.TempDir(), "long.mkv")
	out, err := exec.Command("ffmpeg", "-v", "error", "-nostdin",
		"-f", "lavfi", "-i", "testsrc2=size=64x64:rate=120", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "274", "-c:v", "libx264", "-preset", "ultrafast", "-g", "1", "-bf", "0", "-sc_threshold", "0",
		"-c:a", "eac3", "-ac", "6", "-b:a", "384k", "-write_crc32", "0", path).CombinedOutput()
	if err != nil {
		t.Fatalf("fixture: %v: %s", err, out)
	}
	keepOnlyTheFirstCuePoint(t, path)
	source := fileSource(t, path, "mkv", 274*TicksPerSecond)
	timeline, err := ReadTimeline(context.Background(), source, source.Media.MediaStreams[0])
	if err != nil {
		t.Fatal(err)
	}
	if timeline.Len() != 1 {
		t.Fatalf("timeline.Len() = %d, want one segment from the sparse index", timeline.Len())
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, path) }))
	t.Cleanup(server.Close)
	plan, err := Choose(source.Media, Request{Profile: testProfile("2")})
	if err != nil {
		t.Fatal(err)
	}
	// The dense copy inflates past the small budget other tests use, so this one
	// reserves headroom and serves the committed segment through a real lease.
	cache, err := openAudioCache(t.TempDir(), 1<<40)
	if err != nil {
		t.Fatal(err)
	}
	var tracks []movieTrack
	err = runFFmpeg(context.Background(), "ffmpeg", runSpec{Input: server.URL, Plan: *plan, Timeline: timeline, Start: 0, End: 1,
		Init:   func(_ []byte, found []movieTrack) error { tracks = found; return nil },
		Writer: func(index int) (*cacheWriter, error) { return cache.begin(fmt.Sprint(index)) },
		Commit: func(index int, w *cacheWriter) error { return w.commit(func() bool { return true }) },
	})
	if err != nil {
		t.Fatalf("conversion of the long segment: %v", err)
	}
	f, err := cache.open("0")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if fragments := len(fragmentStamps(t, tracks, data)); fragments <= 32768 {
		t.Fatalf("committed segment carries %d video fragments, want more than 32768", fragments)
	}
}

func TestTimelineRequiresAnInRangeVideoKey(t *testing.T) {
	t.Parallel()
	// Keys at 0.25 s and 0.50 s open nothing when the duration is 0.20 s or 0.25 s: an index without one in-range video key is unplayable.
	for _, duration := range []int64{2 * TicksPerSecond / 10, 25 * TicksPerSecond / 100} {
		if _, err := makeTimeline([]int64{25 * TicksPerSecond / 100, 5 * TicksPerSecond / 10}, duration); !errors.Is(err, ErrIndex) {
			t.Fatalf("duration %d: got %v, want ErrIndex", duration, err)
		}
	}
	// Keys at or past the duration open no segments; a terminal keyframe exactly at the duration still leaves three cuts.
	for _, test := range []struct {
		keys     []int64
		duration int64
		wantLen  int
	}{
		{[]int64{0, 4 * TicksPerSecond, 8 * TicksPerSecond, 10 * TicksPerSecond, 10*TicksPerSecond + 1}, 10 * TicksPerSecond, 3},
		{[]int64{0, 8 * TicksPerSecond}, 12 * TicksPerSecond, 2},
	} {
		if timeline, err := makeTimeline(append([]int64(nil), test.keys...), test.duration); err != nil || timeline.Len() != test.wantLen {
			t.Fatalf("keys %v: got %d segments, %v; want %d", test.keys, timeline.Len(), err, test.wantLen)
		}
	}
}
func TestCompositionSampleRuns(t *testing.T) {
	t.Parallel()
	var table [16]byte
	table[7], table[11], table[12] = 1, 1, 0x80
	for size := range len(table) {
		if _, err := sampleRuns(table[:size], true); !errors.Is(err, ErrIndex) {
			t.Fatalf("size %d: got %v, want %v", size, err, ErrIndex)
		}
	}
	for version, want := range []int64{1 << 31, -1 << 31} {
		table[0] = byte(version)
		runs, err := sampleRuns(table[:], true)
		if err != nil || len(runs) != 1 || runs[0].count != 1 || runs[0].value != want {
			t.Fatalf("version %d: got %v, %v, want one run with offset %d", version, runs, err, want)
		}
	}
}

func TestIndexedContainers(t *testing.T) {
	for _, container := range []string{"mkv", "mp4"} {
		t.Run(container, func(t *testing.T) {
			path := ffmpegFixture(t, container)
			source := fileSource(t, path, container, 40*TicksPerSecond)
			timeline, err := ReadTimeline(context.Background(), source, source.Media.MediaStreams[0])
			if err != nil {
				t.Fatal(err)
			}
			if timeline.Len() < 8 || timeline.Len() > 11 {
				t.Fatalf("cuts %v", timeline.Cuts)
			}
			for i := 1; i < timeline.Len(); i++ {
				if timeline.Cuts[i] <= timeline.Cuts[i-1] {
					t.Fatal("non increasing index")
				}
			}
		})
	}
}
func TestRealFFmpegWindows(t *testing.T) {
	path := ffmpegFixture(t, "mkv")
	source := fileSource(t, path, "mkv", 40*TicksPerSecond)
	timeline, err := ReadTimeline(context.Background(), source, source.Media.MediaStreams[0])
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, path) }))
	defer server.Close()
	cache, err := openAudioCache(t.TempDir(), 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cache.Close() }()
	var firstTracks []movieTrack
	var initData []byte
	for _, start := range []int{0, 4, 1} {
		plan, err := Choose(source.Media, Request{Profile: testProfile("2")})
		if err != nil {
			t.Fatal(err)
		}
		err = runFFmpeg(context.Background(), "ffmpeg", runSpec{Input: server.URL, Plan: *plan, Timeline: timeline, Start: start, End: start + 2,
			Init: func(b []byte, tracks []movieTrack) error {
				if firstTracks == nil {
					firstTracks = tracks
					initData = append([]byte(nil), b...)
				} else if !sameTracks(firstTracks, tracks) {
					return fmt.Errorf("initialization changed")
				}
				return nil
			},
			Writer: func(index int) (*cacheWriter, error) { return cache.begin(fmt.Sprint(index)) },
			Commit: func(index int, w *cacheWriter) error { return w.commit(nil) },
		})
		if err != nil {
			t.Fatalf("window %d: %v", start, err)
		}
		joined := filepath.Join(t.TempDir(), "window.mp4")
		out, e := os.Create(joined)
		if e != nil {
			t.Fatal(e)
		}
		_, _ = out.Write(initData)
		for i := start; i < start+2; i++ {
			f, e := cache.open(fmt.Sprint(i))
			if e != nil {
				t.Fatalf("segment %d: %v", i, e)
			}
			_, e = io.Copy(out, f)
			_ = f.Close()
			if e != nil {
				t.Fatal(e)
			}
		}
		_ = out.Close()
		cmd := exec.Command("ffmpeg", "-v", "error", "-nostdin", "-i", joined, "-map", "0:v:0", "-map", "0:a:0", "-fps_mode", "passthrough", "-enc_time_base:v", "demux", "-f", "null", "-")
		if output, e := cmd.CombinedOutput(); e != nil || len(output) != 0 {
			t.Fatalf("decode window %d: %v %s", start, e, output)
		}
	}
}
func TestCachePinsAndReservation(t *testing.T) {
	c, err := openAudioCache(t.TempDir(), 8)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := c.store("a", []byte("12345678")); err != nil {
		t.Fatal(err)
	}
	a, err := c.open("a")
	if err != nil {
		t.Fatal(err)
	}
	if err = c.store("b", []byte("x")); !errors.Is(err, ErrCapacity) {
		t.Fatalf("pinned file evicted: %v", err)
	}
	_ = a.Close()
	if err = c.store("b", []byte("abcd")); err != nil {
		t.Fatal(err)
	}
	if c.has("a") {
		t.Fatal("old artifact retained")
	}
	w, err := c.begin("c")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.Copy(w, strings.NewReader("123456789")); !errors.Is(err, ErrCapacity) {
		t.Fatalf("unbounded write: %v", err)
	}
	w.abort()
	used, reserved, _, _, _, _ := c.stats()
	if used+reserved > 8 || reserved != 0 {
		t.Fatalf("accounting used=%d reserved=%d", used, reserved)
	}
}

func TestCacheProtectsPendingDemand(t *testing.T) {
	c, err := openAudioCache(t.TempDir(), 8)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	c.protect("wanted", 1)
	if err := c.store("wanted", []byte("12345678")); err != nil {
		t.Fatal(err)
	}
	if err := c.store("prefetch", []byte("x")); !errors.Is(err, ErrCapacity) {
		t.Fatalf("requested output was evicted: %v", err)
	}
	reader, err := c.open("wanted")
	if err != nil {
		t.Fatal(err)
	}
	c.protect("wanted", -1)
	if err = c.store("prefetch", []byte("x")); !errors.Is(err, ErrCapacity) {
		t.Fatal("reader lost its pin")
	}
	_ = reader.Close()
	if err = c.store("prefetch", []byte("x")); err != nil {
		t.Fatal(err)
	}
}

func TestCacheRetiredLeaseKeepsPinnedAccounting(t *testing.T) {
	c, err := openAudioCache(t.TempDir(), 16)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := c.store("job/0", []byte("12345678")); err != nil {
		t.Fatal(err)
	}
	lease, err := c.open("job/0")
	if err != nil {
		t.Fatal(err)
	}
	c.dropPrefix("job/")
	if used, _, pinned, _, _, _ := c.stats(); used != 8 || pinned != 8 {
		_ = lease.Close()
		t.Fatalf("retired leased stats: used=%d pinned=%d, want 8/8", used, pinned)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	if used, _, pinned, _, _, _ := c.stats(); used != 0 || pinned != 0 {
		t.Fatalf("after lease close: used=%d pinned=%d, want 0/0", used, pinned)
	}
}

func TestSelectedSubtitlesKeepTheirDeliveryContract(t *testing.T) {
	source := testMedia()
	index := 2
	source.DefaultSubtitleStreamIndex = &index
	source.MediaStreams = append(source.MediaStreams, Stream{Index: 2, Type: "Subtitle", Codec: "subrip", DeliveryMethod: "External", DeliveryURL: "/Videos/item/source/Subtitles/2/0/Stream.vtt"})
	if plan, err := Choose(source, Request{Profile: testProfile("2")}); err != nil || plan == nil {
		t.Fatalf("external subtitle prevented audio conversion: %v", err)
	}
	source.MediaStreams[2].DeliveryMethod = "Encode"
	if _, err := Choose(source, Request{Profile: testProfile("2")}); !errors.Is(err, ErrUnsupported) {
		t.Fatal("subtitle burn-in was silently omitted")
	}
	off := -1
	if plan, err := Choose(source, Request{Profile: testProfile("2"), SubtitleStreamIndex: &off}); err != nil || plan == nil {
		t.Fatal("disabled subtitle prevented conversion")
	}
}

// fragmentStamp is one moof's video fragment time and mfhd sequence number.
type fragmentStamp struct {
	decodeTime uint64
	sequence   uint32
}

// fragmentStamps reads one committed segment's mfhd numbers in emission order; the video time correlates windows since the last traf could be audio.
func fragmentStamps(t *testing.T, tracks []movieTrack, data []byte) []fragmentStamp {
	t.Helper()
	var out []fragmentStamp
	reader := bytes.NewReader(data)
	for {
		kind, _, n, err := readBoxHeader(reader)
		if err == io.EOF {
			return out
		}
		payload := make([]byte, n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.ReadFull(reader, payload); err != nil {
			t.Fatal(err)
		}
		if kind != "moof" {
			continue
		}
		var sequence uint32
		if err := walkBoxes(payload, func(box mp4Box) error {
			if box.kind == "mfhd" && len(box.data) >= 8 {
				sequence = binary.BigEndian.Uint32(box.data[4:])
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		pts, err := fragmentTime(payload, tracks)
		if err != nil {
			t.Fatalf("moof without a video fragment time: %v", err)
		}
		out = append(out, fragmentStamp{decodeTime: uint64(pts), sequence: sequence})
	}
}

func TestReadTimelineIndexesUnrecognizedSampleEntryCodecs(t *testing.T) {
	// ffmpeg writes Dolby Vision HEVC with a dvh1 sample entry; a single-video
	// file must index whatever the conversion copies, regardless of codec tag.
	path := ffmpegMake(t, "mp4", "-t", "10", "-c:v", "libx265", "-preset", "ultrafast", "-threads:v", "1", "-g", "48", "-tag:v", "dvh1", "-strict", "unofficial", "-x265-params", "log-level=error", "-c:a", "eac3", "-ac", "2")
	source := fileSource(t, path, "mp4", 10*TicksPerSecond)
	streams := source.Media.MediaStreams
	timeline, err := ReadTimeline(context.Background(), source, streams[0])
	if err != nil || timeline.Len() < 2 || len(timeline.Keys) < 2 {
		t.Fatalf("dvh1 single-video file: timeline %+v, %v, want indexed segments and keys", timeline, err)
	}
	// Keyed on the wrong track the index must refuse rather than guess, while a lone video track tolerates a sparse metadata index.
	if _, err = ReadTimeline(context.Background(), source, streams[1]); !errors.Is(err, ErrIndex) {
		t.Fatalf("audio stream accepted as the video track: %v", err)
	}
	streams[0].Index = 7
	if _, err = ReadTimeline(context.Background(), source, streams[0]); err != nil {
		t.Fatalf("lone video track rejected over sparse metadata: %v", err)
	}
}
