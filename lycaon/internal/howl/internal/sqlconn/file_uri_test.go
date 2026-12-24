package sqlconn

import (
	"net/url"
	"strings"
	"testing"
)

func TestPrivateWindowsImageURI(t *testing.T) {
	for _, path := range []string{`C:\dir\Möbius #1 &%3fmode=rwc.db`, `\\?\c:\verbatim\#name%20.db`} {
		uri, err := windowsFileURI(path)
		if err != nil {
			t.Fatalf("rejected %q: %v", path, err)
		}
		u, err := url.Parse(uri.String())
		if err != nil || u.Scheme != "file" || u.Host != "" || u.RawQuery != "" || u.Fragment != "" || !strings.HasPrefix(u.Path, "/") {
			t.Fatalf("path became URI metadata: %q (%v)", uri.String(), err)
		}
		// SQLite removes the initial slash before the Windows VFS sees this path.
		got := strings.TrimPrefix(u.Path, "/")
		if !strings.HasPrefix(path, `\\?\`) {
			got = strings.ReplaceAll(got, "/", `\`)
		}
		if got != path {
			t.Fatalf("roundtrip got %q want %q", got, path)
		}
	}
	for _, path := range []string{
		`C:local.db`, `\root.db`, `9:\invalid.db`, `C:\src\..\alias.db`,
		`C:\dir\a.db:stream`, `C:\dir\a.db.`, `C:\dir \a.db`,
		`\\.\PhysicalDrive0`, `\\.\C:\dir\a.db`, `\\?\GLOBALROOT\Device\HarddiskVolume1\a.db`,
		`\\?\UNC\server\share\a.db`, `\\server\share\a.db`,
	} {
		if _, err := windowsFileURI(path); err == nil {
			t.Errorf("accepted noncanonical or device name %q", path)
		}
	}
}
