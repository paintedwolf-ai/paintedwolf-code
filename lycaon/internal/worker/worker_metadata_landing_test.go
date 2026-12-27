//go:build darwin || linux

package worker

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
	"golang.org/x/sys/unix"
)

func TestLandWorkerMetadata(t *testing.T) {
	for _, kind := range []string{"file", "directory"} {
		for _, scenario := range []string{"remove only", "remove one", "other attribute", "attribute conflict", "project mode", "project attribute", "new", "replacement", "mode conflict"} {
			t.Run(kind+"/"+scenario, func(t *testing.T) { landWorkerMetadata(t, kind, scenario) })
		}
	}
	t.Run("hard links", func(t *testing.T) { landWorkerMetadata(t, "file", "hard links") })
}

func landWorkerMetadata(t *testing.T, kind, scenario string) {
	const name = "item"
	const key = "user.seed"
	const second = "user.second"
	directory := kind == "directory"
	source := t.TempDir()
	target := filepath.Join(source, name)
	set := func(k, v string) { testutil.FailErr(t, "project attribute", unix.Lsetxattr(target, k, []byte(v), 0)) }
	if scenario != "new" {
		if directory != (scenario == "replacement") {
			testutil.FailErr(t, "seed directory", os.Mkdir(target, 0755))
		} else {
			testutil.FailErr(t, "seed file", os.WriteFile(target, []byte("base"), 0644))
		}
		set(key, "base")
		if scenario == "remove one" {
			set(second, "kept")
		}
	}
	f := layeredWorkerAt(t, fixtureMountedSelector(), source, workspace.Filesystem{})
	task := f.claim(t)
	w := workerFolder{t: t, root: task.WorkspaceRoot, view: requireMountedView(t, f.selector, task.WorkspaceRoot)}
	core, qp := w.view.Core, w.path(name)
	mode := os.FileMode(0644)
	if directory {
		mode = 0755
	}
	want := "worker"
	var extra string
	done := f.completeWithChange(t, task, func() {
		switch scenario {
		case "remove only", "remove one":
			testutil.FailErr(t, "remove attribute", core.RemoveXattr(qp, key, false))
			want = ""
			if scenario == "remove one" {
				extra = "kept"
			}
		case "project attribute", "project mode", "mode conflict":
			if directory && scenario == "project mode" {
				testutil.FailErr(t, "worker attribute", core.SetXattr(qp, key, []byte(want), false))
				break
			}
			want = "base"
			if directory || scenario == "mode conflict" {
				mode = 0700
				_, err := core.SetAttr(qp, layeredfs.SetAttrRequest{Mode: &mode})
				testutil.FailErr(t, "worker mode", err)
			} else {
				w.write(name)
			}
		case "replacement", "new":
			if scenario == "replacement" {
				err := core.Rename(qp, w.path("prior"))
				testutil.FailErr(t, "move earlier entry", err)
			}
			if directory {
				_, err := core.Mkdir(qp, mode)
				testutil.FailErr(t, "create directory", err)
			} else {
				w.write(name)
			}
			testutil.FailErr(t, "attribute on new entry", core.SetXattr(qp, key, []byte(want), false))
		default:
			testutil.FailErr(t, "worker attribute", core.SetXattr(qp, key, []byte(want), false))
			if scenario == "hard links" {
				_, err := core.Link(qp, w.path("sibling"))
				testutil.FailErr(t, "worker link", err)
			}
		}
	})
	if done.Result == nil || done.Result.ChangeReport == nil || !slices.Contains(done.Result.ChangeReport.ChangedPaths, name) {
		t.Fatalf("missing worker change: %+v", done.Result)
	}
	_, manifest, published, err := session.OpenTaskCheckpointStore(t.Context(), done, "")
	testutil.FailErr(t, "read publication", err)
	saved := false
	for _, entry := range manifest.Entries {
		if entry.Path == qp {
			saved = true
			value, ok := entry.Final.Xattrs[key]
			if string(value) != want || ok != (want != "") {
				t.Fatalf("saved attributes: %v", entry.Final.Xattrs)
			}
		}
	}
	if !published || !saved {
		t.Fatalf("missing publication of %s", name)
	}
	switch scenario {
	case "other attribute", "hard links":
		extra = "person"
		set(second, extra)
	case "attribute conflict":
		set(key, "person")
	case "project attribute":
		want = "person"
		set(key, want)
	case "project mode", "mode conflict":
		mode = 0600
		if directory {
			mode = 0750
		}
		testutil.FailErr(t, "change project mode", os.Chmod(target, mode))
	}
	result, err := newMergeServiceForFixture(t, f).PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{})
	if scenario == "attribute conflict" || scenario == "mode conflict" {
		overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
		if scenario == "attribute conflict" {
			want = "person"
		}
	} else {
		testutil.FailErr(t, "land", err)
		if result.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("expected landing, got %+v", result)
		}
	}
	info, err := os.Stat(target)
	testutil.FailErr(t, "landed entry", err)
	if info.IsDir() != directory || info.Mode().Perm() != mode {
		t.Fatalf("landed mode=%v want directory=%v permissions=%v", info.Mode(), directory, mode)
	}
	for k, value := range map[string]string{key: want, second: extra} {
		if value == "" {
			size, err := unix.Llistxattr(target, nil)
			testutil.FailErr(t, "attribute names size", err)
			names := make([]byte, size)
			n, err := unix.Llistxattr(target, names)
			testutil.FailErr(t, "list attributes", err)
			for _, present := range bytes.Split(names[:n], []byte{0}) {
				if string(present) == k {
					t.Fatalf("unexpected attribute %s", k)
				}
			}
			continue
		}
		buf := make([]byte, 64)
		n, err := unix.Lgetxattr(target, k, buf)
		if err != nil || string(buf[:n]) != value {
			t.Fatalf("attribute %q: bytes=%q err=%v want=%q", k, buf, err, value)
		}
	}
	if scenario == "hard links" {
		other, err := os.Stat(filepath.Join(source, "sibling"))
		testutil.FailErr(t, "read sibling", err)
		if !os.SameFile(info, other) {
			t.Fatal("landing split a worker link")
		}
	}
}
