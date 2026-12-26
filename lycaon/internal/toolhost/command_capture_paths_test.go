package toolhost

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func seedCapture(t *testing.T, root, script string) {
	t.Helper()
	png, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")
	testutil.FailErr(t, "decode snapshot", err)
	testutil.FailErr(t, "write snapshot image", os.WriteFile(filepath.Join(root, "pic.png"), png, 0o644))
	body := script + "\ncp ../pic.png \"$APP_SNAPSHOT\"\n"
	testutil.FailErr(t, "write snapshot program", os.WriteFile(filepath.Join(root, "capture.sh"), []byte(body), 0o755))
}

func TestCommandCaptureRedirects(t *testing.T) {
	for _, mode := range []string{tools.CommandSnapshotCapture, tools.CommandTerminalCapture} {
		for _, tt := range []struct{ name, script, redirects string }{
			{"stdout", "pwd", "> marker"},
			{"append", "pwd", ">> marker"},
			{"stderr", "pwd >&2", "2> marker"},
			{"input", "pwd; cat", "< input > marker"},
		} {
			t.Run(mode+"/"+tt.name, func(t *testing.T) {
				f, gate := commandWithReview(t)
				root, err := filepath.EvalSymlinks(f.Dir)
				testutil.FailErr(t, "resolve project", err)
				seedCapture(t, root, tt.script)
				const cwd = "sub "
				for _, name := range []string{"sub", cwd} {
					dir := filepath.Join(root, name)
					testutil.FailErr(t, "make folder", os.Mkdir(dir, 0o755))
					testutil.FailErr(t, "seed output", os.WriteFile(filepath.Join(dir, "marker"), []byte("original"), 0o644))
					testutil.FailErr(t, "seed input", os.WriteFile(filepath.Join(dir, "input"), []byte(name+"-input"), 0o644))
				}
				args := map[string]any{"command": "/bin/sh ../capture.sh " + tt.redirects, mode: map[string]any{}, "cwd": cwd}
				raw, err := invokeReviewedCommand(t, f, args)
				want := "original"
				if mode == tools.CommandTerminalCapture {
					if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.CommandRedirectionUnsupported {
						t.Fatalf("terminal redirection returned %s, %v", raw, err)
					}
				} else {
					testutil.FailErr(t, "run snapshot", err)
					var result struct {
						OK  bool   `json:"ok"`
						Cwd string `json:"cwd"`
					}
					testutil.FailErr(t, "decode snapshot", json.Unmarshal([]byte(raw), &result))
					if !result.OK || result.Cwd != cwd {
						t.Errorf("capture returned %s", raw)
					}
					dir := filepath.Join(root, cwd)
					want = dir + "\n"
					files := []string{filepath.Join(dir, "marker")}
					switch tt.name {
					case "append":
						want = "original" + want
					case "input":
						want += cwd + "-input"
						files = append(files, filepath.Join(dir, "input"))
					}
					files = append(files, files[0])
					gate.mu.Lock()
					if !slices.Equal(gate.files, files) || !slices.Equal(gate.resolved, files) || !slices.Equal(gate.changes, []string{cwd + "/marker"}) {
						t.Errorf("want %q at approval and review, got %q resolved %q changes %q", files, gate.files, gate.resolved, gate.changes)
					}
					gate.mu.Unlock()
				}
				for _, name := range []string{"sub", cwd} {
					got, err := os.ReadFile(filepath.Join(root, name, "marker"))
					testutil.FailErr(t, "read marker", err)
					expected := "original"
					if name == cwd {
						expected = want
					}
					if string(got) != expected {
						t.Errorf("in %q got %q, want %q", name, got, expected)
					}
				}
			})
		}
	}
}

func TestCaptureRefusesChangedFolderAfterApproval(t *testing.T) {
	for _, link := range []bool{false, true} {
		t.Run(fmt.Sprintf("link=%t", link), func(t *testing.T) {
			f, gate := commandWithReview(t)
			seedCapture(t, f.Dir, "pwd")
			folder := filepath.Join(f.Dir, "cwd")
			other := filepath.Join(f.Dir, "other")
			testutil.FailErr(t, "create other folder", os.Mkdir(other, 0o755))
			if link {
				testutil.FailErr(t, "create source", os.Mkdir(filepath.Join(f.Dir, "first"), 0o755))
				testutil.FailErr(t, "link source", os.Symlink("first", folder))
			} else {
				testutil.FailErr(t, "create source", os.Mkdir(folder, 0o755))
			}
			changed := false
			gate.afterApproval = func() error {
				if err := os.Rename(folder, folder+".held"); err != nil {
					return err
				}
				var err error
				if link {
					err = os.Symlink("other", folder)
				} else {
					err = os.Rename(other, folder)
				}
				changed = err == nil
				return err
			}
			raw, err := invokeReviewedCommand(t, f, map[string]any{"command": "/bin/sh ../capture.sh > marker", "snapshot_capture": map[string]any{}, "cwd": "cwd"})
			if !changed || err == nil {
				t.Errorf("changed=%t capture returned %s, %v", changed, raw, err)
			}
			for _, path := range []string{folder, folder + ".held"} {
				if _, err := os.Stat(filepath.Join(path, "marker")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("redirect after replacement in %q: %v", path, err)
				}
			}
		})
	}
}

func TestSnapshotChecksFolderAtPublication(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("replace=%t", replace), func(t *testing.T) {
			f, gate := commandWithReview(t)
			branch, coord, calls := commandWorker(t, f, false)
			const cwd = "sub "
			dir := filepath.Join(branch, cwd)
			testutil.FailErr(t, "make folder", os.Mkdir(dir, 0o755))
			seedCapture(t, branch, "pwd")
			replaced := false
			if replace {
				gate.afterReview = func() error {
					if err := os.Rename(dir, dir+".held"); err != nil {
						return err
					}
					err := os.Mkdir(dir, 0o755)
					replaced = err == nil
					return err
				}
			}
			raw, err := invokeReviewedCommand(t, f, map[string]any{"command": "/bin/sh ../capture.sh >> 'z '", "snapshot_capture": map[string]any{}, "cwd": cwd})
			testutil.FailErr(t, "run capture", err)
			var result struct {
				OK bool `json:"ok"`
			}
			testutil.FailErr(t, "read capture result", json.Unmarshal([]byte(raw), &result))
			if replaced != replace || result.OK == replace {
				t.Fatalf("folder changed=%t, result=%s", replaced, raw)
			}
			if replaced {
				for _, folder := range []string{dir, dir + ".held"} {
					if _, err := os.Stat(filepath.Join(folder, "z ")); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("redirect published after replacement in %q: %v", folder, err)
					}
				}
				return
			}
			const rel = "sub /z "
			reservations, err := calls.ListActiveReservations(t.Context(), f.Session)
			testutil.FailErr(t, "read worker reservations", err)
			body, err := os.ReadFile(filepath.Join(branch, rel))
			testutil.FailErr(t, "read worker redirect", err)
			if touches := coord.Touches.Paths("job"); string(body) != dir+"\n" || !slices.Equal(touches, []string{rel}) || len(reservations) != 1 || reservations[0].Path != rel {
				t.Fatalf("capture from %q touched %q reserved %+v", body, touches, reservations)
			}
		})
	}
}
