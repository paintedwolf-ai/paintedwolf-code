package grantedpath_test

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil/grantedpath"
)

func TestRuntimeCoversFromPathGrantsSource(t *testing.T) {
	t.Parallel()
	dir := pathgrant.Canonical(t.TempDir())
	file := filepath.Join(dir, "notes.txt")
	child := filepath.Join(dir, "sub", "deep.txt")
	sibling := filepath.Join(filepath.Dir(dir), filepath.Base(dir)+"-sibling", "notes.txt")

	var grants []pathgrant.Path
	rt := grantedpath.NewRuntime()
	rt.SetPathGrantsSource(func(session, project string) []pathgrant.Path {
		if session == "chat-1" || project == "proj-1" {
			return grants
		}
		return nil
	})

	// Exact write grant covers read and write of that file only.
	grants = []pathgrant.Path{{Path: file, Access: pathgrant.AccessWrite, Tree: false}}
	if g, ok := rt.Covers("chat-1", "", file, grantedpath.ModeWrite); !ok || g.Mode != grantedpath.ModeWrite || g.Tree {
		t.Fatalf("exact write grant did not cover file write: %+v ok=%v", g, ok)
	}
	if _, ok := rt.Covers("chat-1", "", file, grantedpath.ModeRead); !ok {
		t.Fatal("exact write grant did not cover file read")
	}
	if _, ok := rt.Covers("chat-1", "", child, grantedpath.ModeRead); ok {
		t.Fatal("exact file grant covered unrelated descendant")
	}
	if _, ok := rt.Covers("chat-2", "proj-2", file, grantedpath.ModeWrite); ok {
		t.Fatal("other chat/project inherited grant")
	}

	// Read tree grant covers descendants for read only, never write, never siblings.
	grants = []pathgrant.Path{{Path: dir, Access: pathgrant.AccessRead, Tree: true}}
	if g, ok := rt.Covers("chat-1", "", child, grantedpath.ModeRead); !ok || g.Mode != grantedpath.ModeRead || !g.Tree {
		t.Fatalf("read tree grant did not cover descendant read: %+v ok=%v", g, ok)
	}
	if _, ok := rt.Covers("chat-1", "", child, grantedpath.ModeWrite); ok {
		t.Fatal("read tree grant covered write")
	}
	if _, ok := rt.Covers("chat-1", "", sibling, grantedpath.ModeRead); ok {
		t.Fatal("read tree grant covered prefix-collision sibling")
	}

	// Project-scoped durable grants apply when project matches.
	if _, ok := rt.Covers("chat-other", "proj-1", child, grantedpath.ModeRead); !ok {
		t.Fatal("project-scoped path grant did not apply for matching project")
	}
}
