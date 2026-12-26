//go:build linux || darwin

package project

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

func TestInterruptedSaveKeepsPathBytes(t *testing.T) {
	for _, action := range []string{"retry", "cancel", "resume removal"} {
		t.Run(action, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t)
			name := "entry"
			if runtime.GOOS == "linux" {
				name += "\xff"
			}
			const target = "entry\xfe"
			testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(f.source, name), []byte("work"), 0o600))
			testutil.FailErr(t, "create link", os.Symlink(target, filepath.Join(f.source, "z-link")))
			var err error
			f.digest, err = workspace.TreeSHA256(t.Context(), f.source)
			testutil.FailErr(t, "hash draft", err)
			if action == "resume removal" {
				stopPromotionAt(t, f, reg, string(PromotionStaged), true)
				engine := NewPromotionEngine(f.reopen(t), nil)
				engine.stageHooks = &stageTestHooks{removeTree: func(path string) error {
					testutil.FailErr(t, "remove one file", os.Remove(filepath.Join(path, "idea.txt")))
					return errPromotionCrash
				}}
				_, err = engine.Cancel(t.Context(), f.projectID)
			} else {
				engine := NewPromotionEngine(reg, nil)
				engine.stageHooks = &stageTestHooks{onSymlink: func(rel, _ string) error {
					if rel == "z-link" {
						return errPromotionCrash
					}
					return nil
				}}
				_, err = engine.Run(t.Context(), f.projectID)
			}
			if !errors.Is(err, errPromotionCrash) {
				t.Fatalf("interrupted save returned %v", err)
			}
			stage, _ := promotionPaths(f.projectID, f.destination)
			verifyStageAction(t, f, f.reopen(t), stage, false, action != "retry", false, nil)
			root := f.source
			if action == "retry" {
				root = f.destination
			}
			if data, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(data) != "work" {
				t.Fatalf("file after restart = %q, %v", data, err)
			}
			if got, err := os.Readlink(filepath.Join(root, "z-link")); err != nil || got != target {
				t.Fatalf("link after restart = %q, %v", got, err)
			}
		})
	}
}
