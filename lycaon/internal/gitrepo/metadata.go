package gitrepo

import (
	"os"
	"path/filepath"
	"strings"
)

// PrivateMetadataDirs returns the initial layout for a sanitized working copy.
func PrivateMetadataDirs() []string {
	return []string{"refs/heads", "refs/tags", "objects/info", "objects/pack", "info", "logs"}
}

// CreateBorrowing fills dir with a bare scratch repository that reads the
// objects of the given folders and holds none of its own.
func CreateBorrowing(dir string, objectDirs ...string) error {
	for _, sub := range []string{"objects/info", "objects/pack", "refs"} {
		if err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(sub)), 0o700); err != nil {
			return err
		}
	}
	var alternates strings.Builder
	for _, objects := range objectDirs {
		alternates.WriteString(objects + "\n")
	}
	for name, content := range map[string]string{
		"HEAD":                    "ref: refs/heads/main\n",
		"config":                  "[core]\n\trepositoryformatversion = 0\n\tbare = true\n",
		"objects/info/alternates": alternates.String(),
	} {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(name)), []byte(content), 0o600); err != nil {
			return err
		}
	}
	return nil
}
