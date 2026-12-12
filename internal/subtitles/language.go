package subtitles

import (
	"strings"

	"golang.org/x/text/language"
)

// NeutralLanguage labels a subtitle track whose language Emby did not state.
// Missing, empty and und values all list and serve under it.
const NeutralLanguage = "und"

// NormalizeLanguage reduces an Emby language to one common BCP 47 tag so the
// bibliographic and terminological aliases agree: chi, zho and zh all become
// "zh"; eng becomes "en". A tag that already carries a script or region keeps
// it, so zh-Hans stays zh-Hans and pt-BR stays pt-BR. Missing, empty and
// "und" are reported as NeutralLanguage.
//
// The tag is metadata only. Track identity is the stream index, and nothing
// compares languages between tracks.
func NormalizeLanguage(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return NeutralLanguage
	}
	tag, err := language.Parse(raw)
	if err != nil {
		return NeutralLanguage
	}
	if primary, _, _ := strings.Cut(tag.String(), "-"); primary == "und" {
		return NeutralLanguage
	}
	return tag.String()
}
