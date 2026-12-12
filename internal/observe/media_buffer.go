package observe

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const mediaBufferIdentityMaxBytes = 256

// SanitizeMediaBufferIdentity bounds display text and normalizes whitespace at capture and projection.
func SanitizeMediaBufferIdentity(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	var builder strings.Builder
	builder.Grow(min(len(value), mediaBufferIdentityMaxBytes))
	space := false
	for _, character := range value {
		if unicode.IsSpace(character) {
			space = builder.Len() > 0
			continue
		}
		if unicode.IsControl(character) {
			continue
		}
		if space {
			if builder.Len() >= mediaBufferIdentityMaxBytes {
				break
			}
			builder.WriteByte(' ')
			space = false
		}
		if builder.Len()+utf8.RuneLen(character) > mediaBufferIdentityMaxBytes {
			break
		}
		builder.WriteRune(character)
	}
	return builder.String()
}
