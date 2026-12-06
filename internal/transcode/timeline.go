package transcode

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
)

const (
	maxIndexBytes    = 24 << 20
	maxIndexRequests = 512
	maxSeekHeadBytes = 1 << 20
	maxKeyframes     = 200_000
	maxDurationTicks = 72 * 3600 * TicksPerSecond
	segmentTarget    = 4 * TicksPerSecond
)

type Timeline struct {
	Cuts []int64 // original presentation timestamps; first boundary is zero
	Keys []int64
}

func (t Timeline) Len() int { return len(t.Cuts) - 1 }
func (t Timeline) Segment(ticks int64) int {
	return max(0, min(t.Len()-1, sort.Search(len(t.Cuts), func(i int) bool { return t.Cuts[i] > ticks })-1))
}

func makeTimeline(keys []int64, duration int64) (Timeline, error) {
	if len(keys) == 0 || len(keys) > maxKeyframes || duration <= 0 || duration > maxDurationTicks {
		return Timeline{}, ErrIndex
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	unique := make([]int64, 0, len(keys))
	for _, k := range keys {
		if k >= 0 && k < duration && (len(unique) == 0 || k > unique[len(unique)-1]) {
			unique = append(unique, k)
		}
	}
	if len(unique) == 0 || unique[0] > TicksPerSecond {
		return Timeline{}, ErrIndex
	}
	cuts := []int64{0}
	next := segmentTarget
	for _, k := range unique {
		if k >= next {
			cuts = append(cuts, k)
			next = k + segmentTarget
		}
	}
	if duration-cuts[len(cuts)-1] < TicksPerSecond/10 && len(cuts) > 1 {
		cuts = cuts[:len(cuts)-1]
	}
	cuts = append(cuts, duration)
	return Timeline{Cuts: cuts, Keys: unique}, nil
}

type indexReader struct {
	ctx      context.Context
	source   Source
	used     int64
	requests int
	blocks   map[int64][]byte
}

func (r *indexReader) read(offset, n int64) ([]byte, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	if offset < 0 || n < 0 || offset > r.source.Media.Size || n > r.source.Media.Size-offset || n > maxIndexBytes {
		return nil, ErrIndex
	}
	if n == 0 {
		return []byte{}, nil
	}
	if n > 4096 {
		return r.fetch(offset, n)
	}
	first, last := offset/4096*4096, (offset+n-1)/4096*4096
	for page := first; ; page += 4096 {
		if r.blocks[page] == nil {
			b, err := r.fetch(page, min(4096, r.source.Media.Size-page))
			if err != nil {
				return nil, err
			}
			r.blocks[page] = b
		}
		if page == last {
			break
		}
	}
	if first == last {
		return r.blocks[first][offset-first : offset-first+n], nil
	}
	return append(append([]byte(nil), r.blocks[first][offset-first:]...), r.blocks[last][:offset+n-last]...), nil
}
func (r *indexReader) fetch(offset, n int64) ([]byte, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	if n > maxIndexBytes-r.used || r.requests >= maxIndexRequests {
		return nil, ErrIndex
	}
	r.requests++
	body, _, err := r.source.Open(r.ctx, offset, n)
	if err != nil || body == nil {
		if body != nil {
			_ = body.Close()
		}
		return nil, r.sourceErr()
	}
	b := make([]byte, int(n))
	got, readErr := io.ReadFull(body, b)
	closeErr := body.Close()
	r.used += int64(got)
	if readErr != nil || closeErr != nil {
		return nil, r.sourceErr()
	}
	return b, nil
}
func (r *indexReader) sourceErr() error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	return ErrSource
}

func ReadTimeline(ctx context.Context, source Source, video Stream) (timeline Timeline, err error) {
	defer func() {
		if recover() != nil {
			timeline, err = Timeline{}, ErrIndex
		}
	}()
	if source.Open == nil || source.Media.Size <= 0 {
		return Timeline{}, ErrSource
	}
	r := &indexReader{ctx: ctx, source: source, blocks: make(map[int64][]byte)}
	switch strings.ToLower(source.Media.Container) {
	case "mkv", "matroska":
		return matroskaTimeline(r, video)
	case "mp4", "mov":
		return mp4Timeline(r, video)
	default:
		return Timeline{}, ErrIndex
	}
}

func ebmlVint(b []byte, keep bool) (uint64, int, error) {
	if len(b) == 0 || b[0] == 0 {
		return 0, 0, ErrIndex
	}
	n := 1
	for b[0]&(1<<uint(8-n)) == 0 {
		n++
		if n > 8 {
			return 0, 0, ErrIndex
		}
	}
	if len(b) < n || (keep && n > 4) {
		return 0, 0, ErrIndex
	}
	v := uint64(b[0])
	if !keep {
		v &= uint64((1 << uint(8-n)) - 1)
	}
	for _, x := range b[1:n] {
		v = v<<8 | uint64(x)
	}
	return v, n, nil
}

type element struct {
	id         uint64
	start, end int64
	unknown    bool
}

func (r *indexReader) ebml(offset, boundary int64) (element, error) {
	if offset < 0 || offset >= boundary || boundary > r.source.Media.Size {
		return element{}, ErrIndex
	}
	b, err := r.read(offset, min(12, boundary-offset))
	if err != nil {
		return element{}, err
	}
	id, n, err := ebmlVint(b, true)
	if err != nil {
		return element{}, err
	}
	size, m, err := ebmlVint(b[n:], false)
	if err != nil {
		return element{}, err
	}
	start := offset + int64(n+m)
	unknown := size == uint64(1)<<uint(7*m)-1
	if unknown {
		size = uint64(boundary - start)
	}
	if size > uint64(boundary-start) {
		return element{}, ErrIndex
	}
	return element{id: id, start: start, end: start + int64(size), unknown: unknown}, nil
}
func elements(b []byte, visit func(uint64, []byte) error) error {
	for off := 0; off < len(b); {
		id, n, err := ebmlVint(b[off:], true)
		if err != nil {
			return err
		}
		size, m, err := ebmlVint(b[off+n:], false)
		if err != nil {
			return err
		}
		start := off + n + m
		if size == uint64(1)<<uint(7*m)-1 || size > uint64(len(b)-start) {
			return ErrIndex
		}
		end := start + int(size)
		if err = visit(id, b[start:end]); err != nil {
			return err
		}
		off = end
	}
	return nil
}
func unsigned(b []byte) (uint64, error) {
	if len(b) == 0 || len(b) > 8 {
		return 0, ErrIndex
	}
	var v uint64
	for _, x := range b {
		v = v<<8 | uint64(x)
	}
	return v, nil
}

// selectCandidate picks the video track a conversion copies: the exact
// stream position the worker passes to ffmpeg, or the lone video track when
// sparse metadata never knew another track. Anything else cannot be bound to
// the converted stream and is rejected rather than silently keyed on the
// wrong track. Codecs play no part: the plan already names one stream index.
func selectCandidate(ordinals []int, planned Stream) int {
	if planned.Type != "Video" {
		return -1
	}
	for i, ordinal := range ordinals {
		if ordinal == planned.Index {
			return i
		}
	}
	if len(ordinals) == 1 {
		return 0
	}
	return -1
}

func matroskaTimeline(r *indexReader, planned Stream) (Timeline, error) {
	var segment element
	for offset, n := int64(0), 0; n < 4 && offset < r.source.Media.Size; n++ {
		e, err := r.ebml(offset, r.source.Media.Size)
		if err != nil {
			return Timeline{}, err
		}
		if e.id == 0x18538067 {
			segment = e
			break
		}
		if e.unknown {
			return Timeline{}, ErrIndex
		}
		offset = e.end
	}
	if segment.id == 0 {
		return Timeline{}, ErrIndex
	}
	positions, seenSeekHeads, secondarySeekHead := map[uint64]int64{}, map[int64]bool{}, int64(-1)
	// Only the singleton elements the timeline consumes must agree on one
	// offset. RFC 9559 lets a SeekHead reference distinct Clusters, so repeated
	// Cluster targets are legal and are ignored here.
	singleton := func(id uint64) bool {
		switch id {
		case 0x1549a966, 0x1654ae6b, 0x1c53bb6b, 0x114d9b74:
			return true
		}
		return false
	}
	record := func(id uint64, p int64) error {
		if !singleton(id) {
			return nil
		}
		if prev, ok := positions[id]; ok && prev != p {
			return ErrIndex
		}
		positions[id] = p
		return nil
	}
	parseSeekHead := func(headOffset int64, e element, allowSecondary bool) error {
		seenSeekHeads[headOffset] = true
		if e.unknown || e.end-e.start > maxSeekHeadBytes {
			return ErrIndex
		}
		b, err := r.read(e.start, e.end-e.start)
		if err != nil {
			return err
		}
		return elements(b, func(id uint64, b []byte) error {
			if id != 0x4dbb {
				return nil
			}
			var target, pos uint64
			var seen uint8
			if err := elements(b, func(id uint64, b []byte) error {
				if id != 0x53ab && id != 0x53ac {
					return nil
				}
				v, err := unsigned(b)
				bit := uint8(1)
				if id == 0x53ac {
					bit, pos = 2, v
				} else {
					target = v
				}
				if err != nil || seen&bit != 0 {
					return ErrIndex
				}
				seen |= bit
				return nil
			}); err != nil || seen != 3 || pos >= uint64(segment.end-segment.start) {
				return ErrIndex
			}
			p := segment.start + int64(pos)
			if target == 0x114d9b74 {
				if allowSecondary && secondarySeekHead < 0 && !seenSeekHeads[p] {
					secondarySeekHead = p
				}
				return nil
			}
			return record(target, p)
		})
	}
	for offset, n := segment.start, 0; offset < segment.end && n < 32; n++ {
		e, err := r.ebml(offset, segment.end)
		if err != nil {
			return Timeline{}, err
		}
		if e.id == 0x1f43b675 {
			break
		}
		if e.unknown {
			return Timeline{}, ErrIndex
		}
		if e.id == 0x114d9b74 {
			err = parseSeekHead(offset, e, true)
		} else {
			err = record(e.id, offset)
		}
		if err != nil {
			return Timeline{}, err
		}
		offset = e.end
	}
	if (positions[0x1549a966] == 0 || positions[0x1654ae6b] == 0 || positions[0x1c53bb6b] == 0) && secondarySeekHead >= 0 && !seenSeekHeads[secondarySeekHead] {
		se, err := r.ebml(secondarySeekHead, segment.end)
		if err != nil {
			return Timeline{}, err
		}
		if se.id != 0x114d9b74 {
			return Timeline{}, ErrIndex
		}
		if err := parseSeekHead(secondarySeekHead, se, false); err != nil {
			return Timeline{}, err
		}
	}
	load := func(id uint64) ([]byte, error) {
		p, ok := positions[id]
		if !ok {
			return nil, ErrIndex
		}
		e, err := r.ebml(p, segment.end)
		if err != nil {
			return nil, err
		}
		if e.id != id || e.unknown {
			return nil, ErrIndex
		}
		return r.read(e.start, e.end-e.start)
	}
	info, err := load(0x1549a966)
	if err != nil {
		return Timeline{}, err
	}
	scale := uint64(1_000_000)
	duration := float64(0)
	if err = elements(info, func(id uint64, b []byte) error {
		switch id {
		case 0x2ad7b1:
			var e error
			scale, e = unsigned(b)
			return e
		case 0x4489:
			if len(b) == 4 {
				duration = float64(math.Float32frombits(binary.BigEndian.Uint32(b)))
			} else if len(b) == 8 {
				duration = math.Float64frombits(binary.BigEndian.Uint64(b))
			} else {
				return ErrIndex
			}
		}
		return nil
	}); err != nil || scale == 0 || scale > 1_000_000_000 {
		return Timeline{}, ErrIndex
	}
	durationTicks := r.source.Media.RunTimeTicks
	if duration > 0 && !math.IsInf(duration, 0) && !math.IsNaN(duration) && duration*float64(scale)/100 <= float64(maxDurationTicks) {
		durationTicks = int64(duration * float64(scale) / 100)
	}
	tracks, err := load(0x1654ae6b)
	if err != nil {
		return Timeline{}, err
	}
	// Entries are numbered in stream order so the planned stream index can pick
	// its video track. A second video track (often an attached picture) must
	// not invalidate the whole file.
	var ordinals []int
	var numbers []uint64
	entries := 0
	if err = elements(tracks, func(id uint64, b []byte) error {
		if id != 0xae {
			return nil
		}
		entries++
		var number, kind uint64
		err := elements(b, func(id uint64, b []byte) error {
			switch id {
			case 0xd7:
				var e error
				number, e = unsigned(b)
				return e
			case 0x83:
				var e error
				kind, e = unsigned(b)
				return e
			}
			return nil
		})
		if err != nil {
			return err
		}
		if kind == 1 && number != 0 {
			ordinals = append(ordinals, entries-1)
			numbers = append(numbers, number)
		}
		return nil
	}); err != nil {
		return Timeline{}, ErrIndex
	}
	selected := selectCandidate(ordinals, planned)
	if selected < 0 {
		return Timeline{}, ErrIndex
	}
	videoTrack := numbers[selected]
	cues, err := load(0x1c53bb6b)
	if err != nil {
		return Timeline{}, err
	}
	keys := make([]int64, 0, 2048)
	err = elements(cues, func(id uint64, b []byte) error {
		if id != 0xbb {
			return nil
		}
		var timecode uint64
		selected := false
		err := elements(b, func(id uint64, b []byte) error {
			if id == 0xb3 {
				var e error
				timecode, e = unsigned(b)
				return e
			}
			if id != 0xb7 {
				return nil
			}
			var track, pos uint64
			random := true
			err := elements(b, func(id uint64, b []byte) error {
				if id == 0xdb {
					random = false
					return nil
				}
				if id != 0xf7 && id != 0xf1 && id != 0xea {
					return nil
				}
				v, e := unsigned(b)
				if id == 0xf7 {
					track = v
				}
				if id == 0xf1 {
					pos = v
				}
				if id == 0xea && v != 0 {
					random = false
				}
				return e
			})
			if track == videoTrack && random {
				if pos >= uint64(segment.end-segment.start) {
					return ErrIndex
				}
				selected = true
			}
			return err
		})
		if err != nil {
			return err
		}
		if selected {
			if timecode > uint64(maxDurationTicks)*100/scale || len(keys) >= maxKeyframes {
				return ErrIndex
			}
			keys = append(keys, int64(timecode*scale/100))
		}
		return nil
	})
	if err != nil {
		return Timeline{}, fmt.Errorf("%w: matroska cues", ErrIndex)
	}
	return makeTimeline(keys, durationTicks)
}
