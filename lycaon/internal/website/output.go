package website

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
)

// Emit writes body to out. With check it writes nothing and fails when out
// differs from body.
func Emit(out string, body []byte, check bool) error {
	if check {
		existing, err := os.ReadFile(out) // #nosec G304 -- path from the caller's sync script
		if err != nil {
			return err
		}
		if !bytes.Equal(existing, body) {
			return fmt.Errorf("%s is stale", out)
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o750); err != nil {
		return err
	}
	return os.WriteFile(out, body, 0o600) // #nosec G306 -- generated site data
}
