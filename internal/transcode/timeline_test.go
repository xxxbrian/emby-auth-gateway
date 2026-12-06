package transcode

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// mp4TimelineFixture assembles a minimal 32-bit MP4 that reaches the video
// track's composition-offset table: one video trak, one stts sample, and a ctts
// box whose payload is exactly table. Only the ctts contents vary per test, so
// a rejection can only come from that table.
func mp4TimelineFixture(table []byte) []byte {
	box := func(kind string, parts ...[]byte) []byte {
		size := 8
		for _, part := range parts {
			size += len(part)
		}
		b := make([]byte, size)
		binary.BigEndian.PutUint32(b, uint32(size))
		copy(b[4:8], kind)
		offset := 8
		for _, part := range parts {
			offset += copy(b[offset:], part)
		}
		return b
	}
	var mvhd, mdhd, stts [16]byte
	binary.BigEndian.PutUint32(mvhd[12:], 1000)  // movie timescale
	binary.BigEndian.PutUint32(mdhd[12:], 12800) // media timescale
	binary.BigEndian.PutUint32(stts[4:], 1)      // one run
	binary.BigEndian.PutUint32(stts[8:], 1)      // one sample
	binary.BigEndian.PutUint32(stts[12:], 512)   // 512 ticks of media time
	var stsd [16]byte
	copy(stsd[12:], "avc1") // one H.264 sample entry
	return box("moov",
		box("mvhd", mvhd[:]),
		box("trak",
			box("mdia",
				box("hdlr", make([]byte, 8), []byte("vide")),
				box("mdhd", mdhd[:]),
				box("minf",
					box("stbl",
						box("stsd", stsd[:]),
						box("stts", stts[:]),
						box("ctts", table),
					),
				),
			),
		),
	)
}

func mp4TimelineSource(data []byte) Source {
	return Source{
		Media: MediaSource{ID: "source", Container: "mp4", Size: int64(len(data)), RunTimeTicks: 40 * TicksPerSecond},
		Open: func(ctx context.Context, offset, length int64) (io.ReadCloser, context.Context, error) {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			return io.NopCloser(io.NewSectionReader(bytes.NewReader(data), offset, length)), ctx, nil
		},
	}
}

func TestReadTimelineShortCompositionTable(t *testing.T) {
	t.Parallel()
	// Version 0 with one entry: one sample and a zero presentation offset.
	entry := make([]byte, 16)
	binary.BigEndian.PutUint32(entry[4:], 1)
	binary.BigEndian.PutUint32(entry[8:], 1)
	for _, test := range []struct {
		name string
		ctts []byte
		open func(context.Context, int64, int64) (io.ReadCloser, context.Context, error)
	}{
		{name: "absent table", ctts: entry[:0]},
		{name: "one byte table", ctts: entry[:1]},
		{name: "two byte table", ctts: entry[:2]},
		{name: "three byte table", ctts: entry[:3]},
		{name: "four byte table", ctts: entry[:4]},
		{name: "five byte table", ctts: entry[:5]},
		{name: "six byte table", ctts: entry[:6]},
		{name: "seven byte table", ctts: entry[:7]},
		{name: "short table from failing source", ctts: entry[:4],
			open: func(context.Context, int64, int64) (io.ReadCloser, context.Context, error) {
				return nil, nil, errors.New("open failed")
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			data := mp4TimelineFixture(test.ctts)
			source := mp4TimelineSource(data)
			if test.open != nil {
				source.Open = test.open
			}
			timeline, err := ReadTimeline(context.Background(), source, Stream{Index: 0, Type: "Video", Codec: "h264"})
			if !errors.Is(err, ErrIndex) || len(timeline.Cuts) != 0 {
				t.Fatalf("ReadTimeline = %+v, %v, want %v", timeline, err, ErrIndex)
			}
			// The bound belongs to the parser, not just to ReadTimeline's
			// recovery: a short table must be rejected before ctts is indexed.
			reader := &indexReader{ctx: context.Background(), source: mp4TimelineSource(data), blocks: map[int64][]byte{}}
			if _, err := mp4Timeline(reader, Stream{Index: 0, Type: "Video", Codec: "h264"}); !errors.Is(err, ErrIndex) {
				t.Fatalf("mp4Timeline = %v, want %v", err, ErrIndex)
			}
		})
	}
	t.Run("complete table", func(t *testing.T) {
		timeline, err := ReadTimeline(context.Background(), mp4TimelineSource(mp4TimelineFixture(entry)), Stream{Index: 0, Type: "Video", Codec: "h264"})
		if err != nil || timeline.Len() != 1 {
			t.Fatalf("ReadTimeline = %+v, %v, want one segment", timeline, err)
		}
	})
}

// twoVideoFixture builds one file whose two video tracks carry visibly
// different keyframe cadences: stream 0 keys every 2 seconds, stream 1 keys
// every 10 seconds. The track a timeline reader chooses is observable in the
// key density it returns.
func twoVideoFixture(t *testing.T, container string) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		if os.Getenv("GATEWAY_REQUIRE_FFMPEG_TESTS") == "1" {
			t.Fatal(err)
		}
		t.Skip("ffmpeg is unavailable")
	}
	audio := "eac3"
	if container != "mkv" {
		audio = "aac"
	}
	path := filepath.Join(t.TempDir(), "twovid."+container)
	args := []string{"-v", "error", "-nostdin", "-f", "lavfi", "-i", "testsrc2=size=64x64:rate=24", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "24",
		"-map", "0:v:0", "-map", "0:v:0", "-map", "1:a:0",
		"-c:v:0", "libx264", "-preset", "ultrafast", "-threads:v:0", "1", "-g:v:0", "48", "-keyint_min:v:0", "48", "-sc_threshold:v:0", "0",
		"-c:v:1", "libx264", "-preset", "ultrafast", "-threads:v:1", "1", "-g:v:1", "240", "-keyint_min:v:1", "240", "-sc_threshold:v:1", "0",
		"-c:a", audio, "-ac", "2", "-b:a", "192k", path}
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, out)
	}
	return path
}

func TestReadTimelineSelectsThePlannedVideoTrack(t *testing.T) {
	for _, container := range []string{"mkv", "mp4"} {
		t.Run(container, func(t *testing.T) {
			path := twoVideoFixture(t, container)
			st, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			media := MediaSource{ID: "twovid", Container: container, Size: st.Size(), RunTimeTicks: 24 * TicksPerSecond, MediaStreams: []Stream{
				{Index: 0, Type: "Video", Codec: "h264"},
				{Index: 1, Type: "Video", Codec: "h264"},
				{Index: 2, Type: "Audio", Codec: "eac3"},
			}}
			source := fileSource(t, path, container, 24*TicksPerSecond)
			source.Media = media
			for _, test := range []struct {
				index        int
				lower, upper int
			}{
				{index: 0, lower: 8, upper: 16}, // 2-second keys over 24 seconds
				{index: 1, lower: 2, upper: 5},  // 10-second keys over 24 seconds
			} {
				timeline, err := ReadTimeline(context.Background(), source, Stream{Index: test.index, Type: "Video", Codec: "h264"})
				if err != nil {
					t.Fatalf("video track %d: %v", test.index, err)
				}
				if len(timeline.Keys) < test.lower || len(timeline.Keys) > test.upper {
					t.Fatalf("video track %d: %d keys %v, want the %d-%d keys of its own cadence", test.index, len(timeline.Keys), timeline.Keys, test.lower, test.upper)
				}
			}
			// With two video tracks the index is the only binding: an audio
			// position and an unbound sparse index must refuse rather than
			// silently key on either video track.
			for _, planned := range []Stream{
				{Index: 2, Type: "Video", Codec: "h264"},
				{Index: 2, Type: "Audio", Codec: "eac3"},
				{Index: 5, Type: "Video", Codec: "h264"},
			} {
				if _, err := ReadTimeline(context.Background(), source, planned); !errors.Is(err, ErrIndex) {
					t.Fatalf("stream %+v: got %v, want %v", planned, err, ErrIndex)
				}
			}
		})
	}
}
