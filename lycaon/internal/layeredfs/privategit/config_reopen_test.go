package privategit

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

const oldPrivateDefaults = "[core]\n\tbare = false\n\tlogallrefupdates = true\n\tcheckStat = minimal\n\ttrustctime = false\n[gc]\n\tauto = 0\n"

func TestMountedConfigAcrossRestarts(t *testing.T) {
	const worker = "# note\n[worker]\n\tvalue = local\n[core]\n\tcheckStat = default\n"
	for _, tc := range []struct{ name, input, want string }{
		{"host and worker", oldPrivateDefaults + worker, privateGitBaseConfig + worker},
		{"one default edited", strings.Replace(oldPrivateDefaults, "minimal", "default", 1), ""},
		{"worker settings", worker + "[core]\n\tcheckStat = minimal\n\ttrustctime = false\n", ""},
		{"continued value", "[worker]\n\tvalue = text\\\n" + oldPrivateDefaults, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trunk, backing := t.TempDir(), t.TempDir()
			testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(trunk, "file"), []byte("base"), 0o600))
			gittest.InitCommit(t, trunk, "base")
			config := layeredfs.QualifiedPath{RootID: "primary", Rel: ".git/config"}
			open := func() *layeredfs.Core {
				return newMountedViewWithManager(t, newTestManager(t, backing), "restart", trunk)
			}
			core := open()
			_, err := core.WriteFile(config, []byte(tc.input), 0o600)
			testutil.FailErr(t, "install worker config", err)
			if tc.want == "" {
				tc.want = tc.input
			}
			for range 2 {
				got, err := open().ReadFile(config)
				testutil.FailErr(t, "reopen mounted config", err)
				if string(got) != tc.want {
					t.Fatalf("reopened config = %q, want %q", got, tc.want)
				}
			}
		})
	}
}

func TestReopenWaitsForConfigWriter(t *testing.T) {
	trunk, backing := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(trunk, "file"), []byte("base"), 0o600))
	gittest.InitCommit(t, trunk, "base")
	open := func() *layeredfs.Core {
		return newMountedViewWithManager(t, newTestManager(t, backing), "locked", trunk)
	}
	config := layeredfs.QualifiedPath{RootID: "primary", Rel: ".git/config"}
	lock := layeredfs.QualifiedPath{RootID: "primary", Rel: ".git/config.lock"}
	first := open()
	_, err := first.WriteFile(config, []byte(oldPrivateDefaults), 0o600)
	testutil.FailErr(t, "install prior config", err)
	_, err = first.WriteFile(lock, []byte("pending"), 0o600)
	testutil.FailErr(t, "start worker write", err)
	next := open()
	if _, err := next.ReadFile(config); !errors.Is(err, layeredfs.ErrGitPending) {
		t.Fatalf("reopen during worker config write = %v", err)
	}
	got, err := first.ReadFile(lock)
	if err != nil || string(got) != "pending" {
		t.Fatalf("worker lock = %q, %v", got, err)
	}
	got, err = first.ReadFile(config)
	if err != nil || string(got) != oldPrivateDefaults {
		t.Fatalf("contended config = %q, %v", got, err)
	}
}
