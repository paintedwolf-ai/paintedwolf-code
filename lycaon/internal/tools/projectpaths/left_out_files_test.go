package projectpaths

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestNewLeftOutFilesTracksHeldReadsAndWorkerBranchNames(t *testing.T) {
	branchDir := t.TempDir()
	secretPath := filepath.Join(branchDir, "sub", ".env")
	plainPath := filepath.Join(branchDir, "sub", "plain.txt")
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(filepath.Dir(secretPath), 0o755))
	testutil.FailErr(t, "seed secret", os.WriteFile(secretPath, []byte("K=1\n"), 0o600))
	testutil.FailErr(t, "seed plain", os.WriteFile(plainPath, []byte("ok\n"), 0o644))

	record := &tools.LeftOutRecord{}
	tc := tools.ToolContext{
		Source:  tools.InvocationSource{WorkerBranchRoot: branchDir},
		Effects: tools.InvocationEffects{LeftOut: record},
	}

	places := func(entry string) projectroot.FilePlaces {
		return projectroot.FilePlaces{Own: []projectroot.Place{{Abs: filepath.ToSlash(entry)}}}
	}
	var seenNamed []string
	lo := NewLeftOutFiles(tc, nil, places, func() *hitl.ReadHolds {
		return &hitl.ReadHolds{
			Key: "holds-key",
			Of: func(file hitl.FoundFile) (hitl.HeldRead, bool) {
				seenNamed = append(seenNamed, file.Named)
				if strings.HasSuffix(file.Path, ".env") {
					return hitl.HeldRead{Location: "environment secrets"}, true
				}
				return hitl.HeldRead{}, false
			},
		}
	})

	if lo.NamesOnly() {
		t.Fatal("NamesOnly() = true without native operation, want false")
	}
	if lo.Key() != "holds-key" {
		t.Fatalf("Key() = %q, want holds-key", lo.Key())
	}
	if !lo.Holds(secretPath) {
		t.Fatal("Holds(.env) = false, want true")
	}
	if lo.Holds(plainPath) {
		t.Fatal("Holds(plain.txt) = true, want false")
	}
	if lo.CopyLacks() {
		t.Fatal("CopyLacks() = true before Leave, want false")
	}
	if !lo.Leave(secretPath) {
		t.Fatal("Leave(.env) = false, want true")
	}
	if lo.Leave(plainPath) {
		t.Fatal("Leave(plain.txt) = true, want false")
	}
	if !lo.CopyLacks() {
		t.Fatal("CopyLacks() = false after Leave, want true")
	}

	wantRel := filepath.Join("sub", ".env")
	foundRel := false
	for _, n := range seenNamed {
		if n == wantRel {
			foundRel = true
			break
		}
	}
	if !foundRel {
		t.Fatalf("worker branch named paths = %v, want %q", seenNamed, wantRel)
	}

	// Nil ReadHolds leaves nothing out and reports empty Key.
	empty := NewLeftOutFiles(tc, nil, places, func() *hitl.ReadHolds { return nil })
	if empty.Key() != "" || empty.Holds(secretPath) || empty.Leave(secretPath) || empty.CopyLacks() {
		t.Fatal("nil ReadHolds should leave nothing out")
	}

	// Canonical directory lookup works for canonicalized paths too.
	canonSecret := filepath.Join(fspath.CanonicalPath(filepath.Dir(secretPath)), ".env")
	if !lo.Holds(canonSecret) {
		t.Fatal("Holds(canonical .env) = false, want true")
	}
}
