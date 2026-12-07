package subtitles

import (
	"bytes"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"
)

var timingLine = regexp.MustCompile(`^((?:[0-9]{2,}:)?[0-5][0-9]:[0-5][0-9][.,][0-9]{3})(\s+-->\s+)((?:[0-9]{2,}:)?[0-5][0-9]:[0-5][0-9][.,][0-9]{3})((?:\s.*)?)$`)

var errEmptyDocument = errors.New("empty subtitle document")

// normalizeText accepts only recognizable, nonempty text-subtitle documents.
// An upstream 200 response containing an HTML error or just WEBVTT is not ready.
func normalizeText(data []byte, format string) ([]byte, string, int, error) {
	if len(data) == 0 {
		return nil, "", 0, errEmptyDocument
	}
	if len(data) > maxOutput || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, "", 0, ErrUnavailable
	}
	s := strings.TrimSpace(strings.TrimPrefix(string(data), "\ufeff"))
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	if s == "" {
		return nil, "", 0, errEmptyDocument
	}
	format = strings.ToLower(strings.TrimPrefix(format, "."))
	if format == "subrip" {
		format = "srt"
	}
	if format == "ssa" {
		format = "ass"
	}
	if format == "webvtt" {
		format = "vtt"
	}
	count := 0
	switch format {
	case "vtt", "srt":
		if format == "vtt" && s == "WEBVTT" {
			return nil, "", 0, errEmptyDocument
		}
		if format == "vtt" && !strings.HasPrefix(s, "WEBVTT\n") && !strings.HasPrefix(s, "WEBVTT ") {
			return nil, "", 0, ErrUnavailable
		}
		lines := strings.Split(s, "\n")
		for i, line := range lines {
			if !timingLine.MatchString(line) {
				continue
			}
			if i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != "" {
				count++
			}
			if format == "srt" {
				// WebVTT timing lines use dot decimals; an empty cue still emits
				// its timing line. Only the two timestamps convert: trailing cue
				// settings are not timestamps and keep their own characters.
				parts := timingLine.FindStringSubmatch(line)
				lines[i] = strings.Replace(parts[1], ",", ".", 1) + parts[2] + strings.Replace(parts[3], ",", ".", 1) + parts[4]
				// The payload runs to the next blank line, or stops at the next
				// recognizable timing line when a source omits the separator.
				// SRT carries inline emphasis, which WebVTT understands, so those
				// tags survive; every other markup character is escaped so a
				// literal "<" or "&" cannot open a tag or entity.
				for j := i + 1; j < len(lines) && strings.TrimSpace(lines[j]) != "" && !timingLine.MatchString(lines[j]); j++ {
					lines[j] = escapeSRTCueText(lines[j])
				}
			}
		}
		if count == 0 {
			if format == "vtt" {
				return nil, "", 0, errEmptyDocument
			}
			return nil, "", 0, ErrUnavailable
		}
		s = strings.Join(lines, "\n") + "\n"
		if format == "srt" {
			s = "WEBVTT\n\n" + s
		}
		format = "vtt"
	case "ass":
		if !strings.HasPrefix(strings.ToLower(s), "[script info]") || !strings.Contains(strings.ToLower(s), "[events]") {
			return nil, "", 0, ErrUnavailable
		}
		for _, line := range strings.Split(s, "\n") {
			if strings.HasPrefix(strings.ToLower(line), "dialogue:") {
				parts := strings.SplitN(line, ",", 10)
				if len(parts) == 10 && strings.TrimSpace(parts[9]) != "" {
					count++
				}
			}
		}
		if count == 0 {
			return nil, "", 0, errEmptyDocument
		}
		s += "\n"
	default:
		return nil, "", 0, ErrUnavailable
	}
	if len(s) > maxOutput {
		return nil, "", 0, ErrCapacity
	}
	return []byte(s), format, count, nil
}

// srtEmphasis and srtMarkup drive cue-text escaping: SRT's u/i/b emphasis tags
// survive because WebVTT shares them, and every other markup character is
// escaped so literal text cannot open a tag or entity. WebVTT tag names are
// lowercase, so recognized tags are rewritten in that spelling; the Emby Web
// overlay parser and VTTCue.getCueAsHTML only build emphasis for it.
var (
	srtEmphasis = regexp.MustCompile(`(?i)</?[uib]>`)
	srtMarkup   = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
)

func escapeSRTCueText(line string) string {
	var out strings.Builder
	last := 0
	for _, loc := range srtEmphasis.FindAllStringIndex(line, -1) {
		out.WriteString(srtMarkup.Replace(line[last:loc[0]]))
		out.WriteString(strings.ToLower(line[loc[0]:loc[1]]))
		last = loc[1]
	}
	out.WriteString(srtMarkup.Replace(line[last:]))
	return out.String()
}

func textCodec(codec string) bool {
	switch strings.ToLower(codec) {
	case "srt", "subrip", "vtt", "webvtt", "ass", "ssa":
		return true
	}
	return false
}

func safeLabel(s string) string {
	if strings.Contains(s, "://") {
		return "[media source]"
	}
	s = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, s)
	r := []rune(s)
	if len(r) > 160 {
		r = r[:160]
	}
	return string(r)
}
