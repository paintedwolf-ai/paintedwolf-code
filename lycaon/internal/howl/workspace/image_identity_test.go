package workspace_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/relation"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestBrokerImageAuthority(t *testing.T) {
	for _, attack := range []string{"replace", "alias", "ledger-alias", "journal", "wal"} {
		t.Run(attack, func(t *testing.T) {
			ctx := t.Context()
			r := roots(root("a", "src"))
			virtual, private := t.TempDir(), t.TempDir()
			d := workspace.NewDirectory(private, nil)
			defer d.Close()
			f, err := d.Capture(ctx, r, r.Scope)
			testutil.FailErr(t, "capture", err)
			b, err := f.StoredBroker(virtual, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
				return fakeSource{}, closer(func() error { return nil }), nil
			})
			testutil.FailErr(t, "image identity", err)
			operand := filepath.Join(virtual, "src.db")
			l, err := b.Open(ctx, operand, false)
			testutil.FailErr(t, "open", err)
			defer l.Close()
			must := func(err error) {
				t.Helper()
				testutil.FailErr(t, "image identity", err)
			}
			data := []byte("original")
			must(os.WriteFile(l.Path, data, 0600))
			must(l.Initialized(ctx))
			must(l.Validate(ctx))
			if err := d.Close(); err == nil {
				t.Fatal("lease failed to retain work area")
			}
			neighbor := filepath.Join(t.TempDir(), "neighbor")
			source := l.Path
			target := neighbor
			switch attack {
			case "replace":
				must(os.Rename(l.Path, neighbor))
				must(os.WriteFile(l.Path, data, 0600))
			case "ledger-alias":
				source = filepath.Join(private, "bindings.sqlite")
			case "wal", "journal":
				source = neighbor
				must(os.WriteFile(source, data, 0600))
				target = l.Path + "-" + attack
			}
			if attack != "replace" {
				must(os.Link(source, target))
			}
			published := false
			publish := func() error { published = true; return nil }
			if attack == "wal" || attack == "journal" {
				release, err := l.Acquire(ctx)
				must(err)
				err = l.Publish(ctx, int64(len(data)), publish)
				release()
				if err == nil || published {
					t.Fatal("published with an unowned journal")
				}
			} else {
				if l.Validate(ctx) == nil || b.Guard(ctx, []string{l.RootID}, publish) == nil || published {
					t.Fatal("rebound image retained authority")
				}
			}
			for _, ro := range []bool{true, false} {
				if next, err := b.Open(ctx, operand, ro); err == nil {
					next.Close()
					t.Fatal("opened untrusted image", ro)
				}
			}
			if attack != "replace" {
				must(os.Remove(target))
				must(l.Validate(ctx))
			}
			must(l.Close())
			if l.Validate(ctx) == nil {
				t.Fatal("closed lease retained authority")
			}
		})
	}
}
