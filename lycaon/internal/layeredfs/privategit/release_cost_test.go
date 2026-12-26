package privategit

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestRepositoryProofCost(t *testing.T) {
	project := t.TempDir()
	gittest.Init(t, project)
	for n := range 20000 {
		name := filepath.Join(project, fmt.Sprintf("file-%d", n))
		testutil.FailErr(t, "populate", os.WriteFile(name, []byte(strings.Repeat(fmt.Sprintf("%06d\n", n), 146)), 0o644))
	}
	gittest.CommitAll(t, project, "initial")
	for n := range 24 {
		testutil.FailErr(t, "change", os.WriteFile(filepath.Join(project, "change"), []byte(fmt.Sprint(n)), 0o644))
		gittest.CommitAll(t, project, "edit")
		gittest.Run(t, project, "branch", fmt.Sprintf("line-%d", n))
	}
	gittest.Run(t, project, "repack", "-ad")
	dir := filepath.Join(project, ".git")
	ctx := t.Context()
	for run := range 2 {
		start := time.Now()
		state, err := ReadRepositoryState(ctx, dir, dir, false)
		testutil.FailErr(t, "read worker metadata", err)
		mid := time.Now()
		ok, err := state.RebuildsFrom(ctx, state.Head, state.Refs, []string{filepath.Join(dir, "objects")})
		if !ok || err != nil {
			t.Fatalf("checkpoint proof %v %v", ok, err)
		}
		end := time.Now()
		current, err := ReadRepositoryState(ctx, dir, dir, true)
		testutil.FailErr(t, "read project objects", err)
		if current.Digest() != state.Digest() {
			t.Fatal("different repository state")
		}
		t.Logf("run=%d refs=%d metadata=%s checkpoint=%s project=%s", run, len(state.Refs), mid.Sub(start), end.Sub(mid), time.Since(end))
	}
}
