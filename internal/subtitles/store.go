package subtitles

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"path/filepath"
	"strings"

	"github.com/xxxbrian/emby-auth-gateway/internal/blobstore"
)

const (
	maxOutput    = 8 << 20
	maxArtifacts = 4096
)

func hash(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = io.WriteString(h, p)
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func openStore(parent string, budget int64) (*blobstore.Store, error) {
	dir := ""
	if parent != "" {
		dir = filepath.Join(parent, "eag-subtitle-artifacts-v1")
	}
	return blobstore.New(blobstore.Config{
		Dir:           dir,
		TempPrefix:    "eag-subtitles-",
		MarkerFile:    ".owner",
		MarkerContent: "gateway-subtitle-artifacts-v1\n",
		Subdir:        "artifacts",
		BudgetBytes:   budget,
		MaxEntries:    maxArtifacts,
		CleanupLegacy: isLegacyArtifactFile,
	})
}

func isLegacyArtifactFile(name string) bool {
	if name == ".partial" {
		return true
	}
	key, format, ok := strings.Cut(name, ".")
	if !ok || (format != "vtt" && format != "ass") {
		return false
	}
	decoded, err := hex.DecodeString(key)
	return err == nil && len(decoded) == sha256.Size
}
