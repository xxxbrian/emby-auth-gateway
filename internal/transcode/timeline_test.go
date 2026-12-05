package transcode

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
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
	return box("moov",
		box("mvhd", mvhd[:]),
		box("trak",
			box("mdia",
				box("hdlr", make([]byte, 8), []byte("vide")),
				box("mdhd", mdhd[:]),
				box("minf",
					box("stbl",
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
			timeline, err := ReadTimeline(context.Background(), source)
			if !errors.Is(err, ErrIndex) || len(timeline.Cuts) != 0 {
				t.Fatalf("ReadTimeline = %+v, %v, want %v", timeline, err, ErrIndex)
			}
			// The bound belongs to the parser, not just to ReadTimeline's
			// recovery: a short table must be rejected before ctts is indexed.
			reader := &indexReader{ctx: context.Background(), source: mp4TimelineSource(data), blocks: map[int64][]byte{}}
			if _, err := mp4Timeline(reader); !errors.Is(err, ErrIndex) {
				t.Fatalf("mp4Timeline = %v, want %v", err, ErrIndex)
			}
		})
	}
	t.Run("complete table", func(t *testing.T) {
		timeline, err := ReadTimeline(context.Background(), mp4TimelineSource(mp4TimelineFixture(entry)))
		if err != nil || timeline.Len() != 1 {
			t.Fatalf("ReadTimeline = %+v, %v, want one segment", timeline, err)
		}
	})
}
