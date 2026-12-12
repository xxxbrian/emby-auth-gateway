package subtitles

import (
	"bytes"
	"errors"
	"html"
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
		if format == "srt" {
			lines, count = normalizeSRTCues(lines)
		} else {
			for i, line := range lines {
				if timingLine.MatchString(line) && i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != "" {
					count++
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

// normalizeSRTCues converts every SRT timing line to WebVTT decimals and
// rewrites each cue payload as WebVTT cue text. A timing line always survives,
// even for an empty cue; only the two timestamps convert, because trailing cue
// settings are not timestamps and keep their own characters. The reported count
// uses the original payload, so a cue whose text was entirely markup still
// counts as a cue rather than making the document look empty.
func normalizeSRTCues(lines []string) ([]string, int) {
	out := make([]string, 0, len(lines))
	count := 0
	for i := 0; i < len(lines); i++ {
		parts := timingLine.FindStringSubmatch(lines[i])
		if parts == nil {
			out = append(out, lines[i])
			continue
		}
		out = append(out, strings.Replace(parts[1], ",", ".", 1)+parts[2]+strings.Replace(parts[3], ",", ".", 1)+parts[4])
		// The payload runs to the next blank line, or stops at the next
		// recognizable timing line when a source omits the separator.
		if i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != "" {
			count++
		}
		for i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != "" && !timingLine.MatchString(lines[i+1]) {
			i++
			// A line that held nothing but markup is dropped instead of written
			// as an empty line: inside a cue payload an empty line ends the cue
			// block, and the rest of that cue would be lost.
			if text := escapeSRTCueText(lines[i]); strings.TrimSpace(text) != "" {
				out = append(out, text)
			}
		}
	}
	return out, count
}

// Match original source tags before decoding entities. Quoted font attributes
// may contain '>', and a tag cannot consume text from the next line.
var (
	srtTag    = regexp.MustCompile(`(?i)(</?[uib]>)|</font[ \t]*>|<font(?:[ \t]+(?:[^<>"']|"[^"<]*"|'[^'<]*')*)?>`)
	srtEntity = regexp.MustCompile(`&(?:#[0-9]+|#[xX][0-9a-fA-F]+|[a-zA-Z][a-zA-Z0-9]*);|&(?:amp|lt|gt|quot|nbsp)\b`)
	srtMarkup = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
)

func escapeSRTCueText(line string) string {
	var out strings.Builder
	last := 0
	for _, loc := range srtTag.FindAllStringSubmatchIndex(line, -1) {
		out.WriteString(escapeSRTLiteral(line[last:loc[0]]))
		if loc[2] >= 0 { // The first capture is a WebVTT emphasis tag.
			out.WriteString(strings.ToLower(line[loc[2]:loc[3]]))
		}
		last = loc[1]
	}
	out.WriteString(escapeSRTLiteral(line[last:]))
	return out.String()
}

func escapeSRTLiteral(text string) string {
	if strings.Contains(text, "&") {
		text = srtEntity.ReplaceAllStringFunc(text, decodeSRTEntity)
	}
	return srtMarkup.Replace(text)
}

func decodeSRTEntity(entity string) string {
	decoded := html.UnescapeString(entity)
	// The HTML decoder accepts legacy prefixes in unknown names like &notit;.
	if len(decoded) > 1 && strings.HasSuffix(decoded, ";") {
		return entity
	}
	// A decoded line break must never terminate a WebVTT cue.
	if strings.ContainsAny(decoded, "\r\n\t") {
		return " "
	}
	return decoded
}

func textCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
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
