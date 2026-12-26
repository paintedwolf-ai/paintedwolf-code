package gitrepo

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
)

// PrivateMetadataDirs returns the initial layout for a sanitized working copy.
func PrivateMetadataDirs() []string {
	return []string{"refs/heads", "refs/tags", "objects/info", "objects/pack", "info", "logs"}
}

// BorrowingMetadataDirs returns the bare layout for a temporary repository
// that reads from alternate object stores.
func BorrowingMetadataDirs() []string {
	return []string{"objects/info", "objects/pack", "refs"}
}

// AlternateEntries encodes each path as one Git record, including paths
// with a newline. Ordinary absolute paths keep their unquoted form.
func AlternateEntries(dirs ...string) string {
	var entries strings.Builder
	for _, dir := range dirs {
		if strings.ContainsAny(dir, "\r\n") || strings.TrimSpace(dir) != dir || strings.HasPrefix(dir, "\"") || strings.HasPrefix(dir, "#") {
			dir = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\r", `\r`, "\n", `\n`).Replace(dir) + `"`
		}
		entries.WriteString(dir)
		entries.WriteByte('\n')
	}
	return entries.String()
}

// WriteAlternates publishes only the stores the host has selected.
func WriteAlternates(gitDir string, mode os.FileMode, dirs ...string) error {
	_, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: gitDir, Rel: "objects/info/alternates"},
		Source:   strings.NewReader(AlternateEntries(dirs...)),
		Mode:     mode,
		DirMode:  0o700,
	})
	return err
}

// AlternatesPath is the last component checked when confining a restored repository.
func AlternatesPath(gitDir string) string {
	return filepath.Join(gitDir, "objects", "info", "alternates")
}
