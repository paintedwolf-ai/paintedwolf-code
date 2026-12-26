package mutation

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
)

func TestGzipAndGunzipDuplicateOperands(t *testing.T) {
	for _, askMode := range []struct {
		name string
		asks bool
	}{
		{name: "no_ask_grant", asks: false},
		{name: "with_review", asks: true},
	} {
		t.Run(askMode.name, func(t *testing.T) {
			for _, tc := range []struct {
				name      string
				cmd       []string
				src       string
				dst       string
				seedSrc   func(*testing.T) []byte
				checkDst  func(*testing.T, []byte)
			}{
				{
					name:    "gzip_no_force",
					cmd:     []string{"gzip", "a.txt", "a.txt"},
					src:     "a.txt",
					dst:     "a.txt.gz",
					seedSrc: func(*testing.T) []byte { return []byte("alpha\n") },
					checkDst: func(t *testing.T, got []byte) {
						t.Helper()
						if s := gunzipString(t, got); s != "alpha\n" {
							t.Fatalf("a.txt.gz decoded = %q, want %q", s, "alpha\n")
						}
					},
				},
				{
					name:    "gzip_force",
					cmd:     []string{"gzip", "-f", "a.txt", "a.txt"},
					src:     "a.txt",
					dst:     "a.txt.gz",
					seedSrc: func(*testing.T) []byte { return []byte("alpha\n") },
					checkDst: func(t *testing.T, got []byte) {
						t.Helper()
						if s := gunzipString(t, got); s != "alpha\n" {
							t.Fatalf("a.txt.gz decoded = %q, want %q", s, "alpha\n")
						}
					},
				},
				{
					name:    "gunzip_no_force",
					cmd:     []string{"gunzip", "a.txt.gz", "a.txt.gz"},
					src:     "a.txt.gz",
					dst:     "a.txt",
					seedSrc: func(t *testing.T) []byte { return gzipBytes(t, []byte("alpha\n")) },
					checkDst: func(t *testing.T, got []byte) {
						t.Helper()
						if string(got) != "alpha\n" {
							t.Fatalf("a.txt = %q, want %q", string(got), "alpha\n")
						}
					},
				},
				{
					name:    "gunzip_force",
					cmd:     []string{"gunzip", "-f", "a.txt.gz", "a.txt.gz"},
					src:     "a.txt.gz",
					dst:     "a.txt",
					seedSrc: func(t *testing.T) []byte { return gzipBytes(t, []byte("alpha\n")) },
					checkDst: func(t *testing.T, got []byte) {
						t.Helper()
						if string(got) != "alpha\n" {
							t.Fatalf("a.txt = %q, want %q", string(got), "alpha\n")
						}
					},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					h := newHarness(t, nil)
					testutil.FailErr(t, "seed "+tc.src, os.WriteFile(h.path(tc.src), tc.seedSrc(t), 0o644))
					h.tc.Files.FileChangeAsks = func(context.Context, tools.FileChange) (bool, error) {
						return askMode.asks, nil
					}
					h.tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error {
						return nil
					}

					r := h.run("", tc.cmd...)
					if r.result.Status == 0 {
						t.Fatalf("%v succeeded unexpectedly; stderr=%q", tc.cmd, r.stderr)
					}
					if !strings.Contains(r.stderr, tc.src) {
						t.Fatalf("%v stderr = %q, want missing source %q named", tc.cmd, r.stderr, tc.src)
					}
					if strings.Contains(r.stderr, "already exists") {
						t.Fatalf("%v stderr = %q, must not blame existing output %q", tc.cmd, r.stderr, tc.dst)
					}
					if !h.absent(tc.src) {
						t.Fatalf("%v left source %q behind", tc.cmd, tc.src)
					}
					dstBytes, err := os.ReadFile(h.path(tc.dst))
					testutil.FailErr(t, "read "+tc.dst, err)
					tc.checkDst(t, dstBytes)
				})
			}
		})
	}
}

func TestGzipAndGunzipSourceChangedBetweenAskAndAnswer(t *testing.T) {
	for _, op := range []struct {
		name       string
		cmd        []string
		src        string
		dst        string
		initial    func(*testing.T) []byte
		modified   func(*testing.T) []byte
		checkKept  func(*testing.T, []byte, bool)
	}{
		{
			name:     "gzip",
			cmd:      []string{"gzip", "a.txt"},
			src:      "a.txt",
			dst:      "a.txt.gz",
			initial:  func(*testing.T) []byte { return []byte("original content\n") },
			modified: func(*testing.T) []byte { return []byte("updated content!\n") },
			checkKept: func(t *testing.T, got []byte, recreatedSame bool) {
				t.Helper()
				want := "updated content!\n"
				if recreatedSame {
					want = "original content\n"
				}
				if string(got) != want {
					t.Fatalf("kept a.txt = %q, want %q", string(got), want)
				}
			},
		},
		{
			name:     "gunzip",
			cmd:      []string{"gunzip", "a.txt.gz"},
			src:      "a.txt.gz",
			dst:      "a.txt",
			initial:  func(t *testing.T) []byte { return gzipBytes(t, []byte("original content\n")) },
			modified: func(t *testing.T) []byte { return gzipBytes(t, []byte("updated content!\n")) },
			checkKept: func(t *testing.T, got []byte, recreatedSame bool) {
				t.Helper()
				want := "updated content!\n"
				if recreatedSame {
					want = "original content\n"
				}
				if s := gunzipString(t, got); s != want {
					t.Fatalf("kept a.txt.gz decoded = %q, want %q", s, want)
				}
			},
		},
	} {
		t.Run(op.name, func(t *testing.T) {
			for _, mutate := range []struct {
				name          string
				recreatedSame bool
				apply         func(*testing.T, string, []byte, []byte)
			}{
				{
					name: "modified_in_place",
					apply: func(t *testing.T, path string, _, next []byte) {
						t.Helper()
						testutil.FailErr(t, "overwrite in place", os.WriteFile(path, next, 0o644))
					},
				},
				{
					name:          "removed_and_recreated",
					recreatedSame: true,
					apply: func(t *testing.T, path string, orig, _ []byte) {
						t.Helper()
						testutil.FailErr(t, "remove original", os.Remove(path))
						testutil.FailErr(t, "recreate file", os.WriteFile(path, orig, 0o644))
						future := time.Now().Add(2 * time.Second)
						testutil.FailErr(t, "bump mtime", os.Chtimes(path, future, future))
					},
				},
			} {
				t.Run(mutate.name, func(t *testing.T) {
					h := newHarness(t, nil)
					origBytes := op.initial(t)
					nextBytes := op.modified(t)
					testutil.FailErr(t, "seed "+op.src, os.WriteFile(h.path(op.src), origBytes, 0o644))

					mutated := false
					h.tc.Files.FileChangeAsks = func(context.Context, tools.FileChange) (bool, error) {
						return true, nil
					}
					h.tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error {
						if !mutated {
							mutated = true
							mutate.apply(t, h.path(op.src), origBytes, nextBytes)
						}
						return nil
					}

					r := h.run("", op.cmd...)
					if r.err == nil {
						t.Fatalf("%v succeeded after %s, want revision conflict", op.cmd, mutate.name)
					}
					var conflict *native.ExecutionRevisionConflict
					if !errors.As(r.err, &conflict) {
						t.Fatalf("%v err = %T (%v), want *native.ExecutionRevisionConflict", op.cmd, r.err, r.err)
					}
					if !strings.Contains(r.stderr, op.src) || !strings.Contains(r.err.Error(), op.src) {
						t.Fatalf("%v conflict must name %q; err=%q stderr=%q", op.cmd, op.src, r.err.Error(), r.stderr)
					}
					if !h.absent(op.dst) {
						t.Fatalf("%v published %q even though %q changed before execution", op.cmd, op.dst, op.src)
					}
					keptBytes, err := os.ReadFile(h.path(op.src))
					testutil.FailErr(t, "read kept "+op.src, err)
					op.checkKept(t, keptBytes, mutate.recreatedSame)
				})
			}
		})
	}
}
