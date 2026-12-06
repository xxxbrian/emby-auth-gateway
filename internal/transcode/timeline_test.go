package transcode

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"sync/atomic"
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

// twoVideoFixture builds one file whose two video tracks carry visibly different keyframe cadences: stream 0 keys
// every 2 seconds, stream 1 keys every 10 seconds. The track a timeline reader chooses is observable in its key density.
func twoVideoFixture(t *testing.T, container string) string {
	t.Helper()
	audio := "eac3"
	if container != "mkv" {
		audio = "aac"
	}
	return ffmpegMake(t, container, "-t", "24",
		"-map", "0:v:0", "-map", "0:v:0", "-map", "1:a:0",
		"-c:v:0", "libx264", "-preset", "ultrafast", "-threads:v:0", "1", "-g:v:0", "48", "-keyint_min:v:0", "48", "-sc_threshold:v:0", "0",
		"-c:v:1", "libx264", "-preset", "ultrafast", "-threads:v:1", "1", "-g:v:1", "240", "-keyint_min:v:1", "240", "-sc_threshold:v:1", "0",
		"-c:a", audio, "-ac", "2", "-b:a", "192k")
}

func TestReadTimelineSelectsThePlannedVideoTrack(t *testing.T) {
	for _, container := range []string{"mkv", "mp4"} {
		t.Run(container, func(t *testing.T) {
			source := fileSource(t, twoVideoFixture(t, container), container, 24*TicksPerSecond)
			for index, bounds := range [][2]int{{8, 16}, {2, 5}} { // 2-second and 10-second keys over 24 seconds
				timeline, err := ReadTimeline(context.Background(), source, Stream{Index: index, Type: "Video", Codec: "h264"})
				if err != nil {
					t.Fatalf("video track %d: %v", index, err)
				}
				if len(timeline.Keys) < bounds[0] || len(timeline.Keys) > bounds[1] {
					t.Fatalf("video track %d: %d keys %v, want the %d-%d keys of its own cadence", index, len(timeline.Keys), timeline.Keys, bounds[0], bounds[1])
				}
			}
			// With two video tracks the index is the only binding: an audio position and an unbound sparse index must refuse
			// rather than silently key on either video track.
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

func TestReadTimelineMatroskaIndexesAndGuards(t *testing.T) {
	t.Parallel()
	idBytes := func(id uint64) []byte {
		b := make([]byte, 8)
		binary.BigEndian.PutUint64(b, id)
		for len(b) > 1 && b[0] == 0 {
			b = b[1:]
		}
		return b
	}
	sizeBytes := func(n uint64) []byte {
		b := make([]byte, 8)
		binary.BigEndian.PutUint64(b, n)
		b[0] |= 1
		return b
	}
	node := func(id uint64, parts ...[]byte) []byte {
		body := bytes.Join(parts, nil)
		return bytes.Join([][]byte{idBytes(id), sizeBytes(uint64(len(body))), body}, nil)
	}
	u64 := func(id, v uint64) []byte {
		b := make([]byte, 8)
		binary.BigEndian.PutUint64(b, v)
		return node(id, b)
	}
	build := func(mode string) (Source, *atomic.Int64) {
		const total int64 = 64 << 30
		ebml := node(0x1a45dfa3, node(0x4282, []byte("matroska")))
		segHdr := bytes.Join([][]byte{idBytes(0x18538067), sizeBytes(uint64(total - int64(len(ebml)) - 12))}, nil)
		base := int64(len(ebml) + len(segHdr))
		infoOff, tracksOff, cuesOff, secOff := base+4096, base+8192, int64(63<<30), int64(63<<30)+4096
		pieces := map[int64][]byte{0: ebml, int64(len(ebml)): segHdr}
		seek := func(id uint64, off int64) []byte {
			parts := [][]byte{node(0x53ab, idBytes(id)), u64(0x53ac, uint64(off-base))}
			if mode == "void" {
				parts = append(parts, node(0xec, make([]byte, 16)), node(0xec))
			}
			return node(0x4dbb, parts...)
		}
		entries := [][]byte{seek(0x1549a966, infoOff), seek(0x1654ae6b, tracksOff), seek(0x1c53bb6b, cuesOff)}
		switch mode {
		case "secondary":
			entries[2] = seek(0x114d9b74, secOff)
			pieces[secOff] = node(0x114d9b74, seek(0x1c53bb6b, cuesOff))
		case "conflict":
			entries = append([][]byte{seek(0x1c53bb6b, cuesOff+64)}, entries...)
		case "unknown":
			entries = append(entries, append([]byte{0xec, 0xff}, make([]byte, 127)...))
		case "longid":
			entries = append(entries, []byte{0x08, 0x01, 0x02, 0x03, 0x04, 0x80})
		case "clusters":
			// RFC 9559 allows a SeekHead to name distinct Cluster elements.
			entries = append(entries, seek(0x1f43b675, base+int64(50<<30)), seek(0x1f43b675, int64(50<<30)))
		}
		head := node(0x114d9b74, entries...)
		void := func(s, e int64) { pieces[s] = bytes.Join([][]byte{idBytes(0xec), sizeBytes(uint64(e - s - 9))}, nil) }
		info := node(0x1549a966, u64(0x2ad7b1, 1_000_000))
		tracks := node(0x1654ae6b, node(0xae, u64(0xd7, 1), u64(0x83, 1), node(0x86, []byte("V_MPEG4/ISO/AVC"))))
		pieces[base], pieces[infoOff], pieces[tracksOff], pieces[int64(50<<30)] = head, info, tracks, node(0x1f43b675)
		void(base+int64(len(head)), infoOff)
		void(infoOff+int64(len(info)), tracksOff)
		void(tracksOff+int64(len(tracks)), int64(50<<30))
		pieces[cuesOff] = node(0x1c53bb6b,
			node(0xbb, u64(0xb3, 0), node(0xb7, u64(0xf7, 1), u64(0xf1, uint64((50<<30)-base)))),
			node(0xbb, u64(0xb3, 4000), node(0xb7, u64(0xf7, 1), u64(0xf1, uint64((50<<30)+4096-base)))),
		)
		var readBytes atomic.Int64
		return Source{
			Media: MediaSource{ID: "mkv", Container: "matroska", Size: total, RunTimeTicks: 40 * TicksPerSecond},
			Open: func(ctx context.Context, offset, length int64) (io.ReadCloser, context.Context, error) {
				if err := ctx.Err(); err != nil {
					return nil, nil, err
				}
				readBytes.Add(length)
				buf := make([]byte, int(length))
				for start, piece := range pieces {
					if a, z := max(offset, start), min(offset+length, start+int64(len(piece))); a < z {
						copy(buf[a-offset:z-offset], piece[a-start:z-start])
					}
				}
				return io.NopCloser(bytes.NewReader(buf)), ctx, nil
			},
		}, &readBytes
	}
	// A final byte at a very large declared size must stay inside the last
	// aligned page instead of advancing to a negative offset.
	t.Run("final page", func(t *testing.T) {
		const size = int64(1 << 62)
		final := size - 1
		reader := &indexReader{ctx: context.Background(), blocks: map[int64][]byte{}, source: Source{
			Media: MediaSource{ID: "mkv", Size: size, RunTimeTicks: 40 * TicksPerSecond},
			Open: func(ctx context.Context, offset, length int64) (io.ReadCloser, context.Context, error) {
				if offset < 0 || length < 0 || offset > final || length > size-offset {
					return nil, nil, ErrIndex
				}
				buf := make([]byte, int(length))
				if offset <= final {
					buf[final-offset] = 0x2a
				}
				return io.NopCloser(bytes.NewReader(buf)), ctx, nil
			},
		}}
		if got, err := reader.read(final, 1); err != nil || len(got) != 1 || got[0] != 0x2a {
			t.Fatalf("read final byte = %x, %v", got, err)
		}
	})
	for _, tc := range []struct {
		mode    string
		wantErr bool
	}{{"secondary", false}, {"void", false}, {"clusters", false}, {"conflict", true}, {"unknown", true}, {"longid", true}} {
		t.Run(tc.mode, func(t *testing.T) {
			src, readBytes := build(tc.mode)
			// One video track: the sparse single-video fallback binds it.
			tl, err := ReadTimeline(context.Background(), src, Stream{Index: 0, Type: "Video", Codec: "h264"})
			if tc.wantErr {
				if !errors.Is(err, ErrIndex) || len(tl.Cuts) != 0 {
					t.Fatalf("got %+v, %v; want ErrIndex", tl, err)
				}
				return
			}
			if err != nil || tl.Len() != 2 || readBytes.Load() > 64<<10 {
				t.Fatalf("got %+v, %v, read=%d", tl, err, readBytes.Load())
			}
		})
	}
}
