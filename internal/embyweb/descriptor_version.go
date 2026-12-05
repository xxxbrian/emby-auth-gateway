//go:build unix

package embyweb

import (
	"strconv"

	"golang.org/x/sys/unix"
)

// injectVersion keys a cached rewrite on the opened descriptor's identity and
// change metadata. Size and mtime alone cannot detect an atomic replacement
// that preserves both, which would serve a stale strong ETag.
func injectVersion(st *unix.Stat_t, known bool) (string, bool) {
	if !known {
		return "", false
	}
	return strconv.FormatUint(uint64(st.Dev), 10) + ":" + strconv.FormatUint(st.Ino, 10) +
		":" + strconv.FormatInt(st.Ctim.Nano(), 10) + ":" + strconv.FormatInt(st.Mtim.Nano(), 10) +
		":" + strconv.FormatInt(st.Size, 10), true
}
