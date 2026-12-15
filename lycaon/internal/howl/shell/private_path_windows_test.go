package shell

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestPrivateWindowsImageNames(t *testing.T) {
	dir := strings.TrimPrefix(t.TempDir(), `\\?\`)
	checkPrivateImage(t, `\\?\`+filepath.Join(dir, "verbatim #50%.sqlite"))
	for _, path := range []string{
		`C:local.db`, `\root.db`, `9:\invalid.db`, `C:\src\..\alias.db`,
		`C:\dir\AUX.db`, `C:\dir\a.db:stream`, `C:\dir\a.db.`, `C:\dir \a.db`,
		`\\.\PhysicalDrive0`, `\\.\C:\dir\a.db`, `\\?\GLOBALROOT\Device\HarddiskVolume1\a.db`,
		`\\?\UNC\server\share\a.db`, `\\server\share\a.db`,
	} {
		if _, err := privatePath(path, false, true); err == nil {
			t.Errorf("accepted noncanonical or device name %q", path)
		}
	}
}
