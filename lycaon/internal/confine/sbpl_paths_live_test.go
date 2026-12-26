package confine_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every valid POSIX filename — including ${...}, $, quotes, backslashes, line
// breaks, and brackets — must get identical deny-below-allow and
// allow-below-deny enforcement from the live sandbox and Boundary.Verdict.
func TestSpecialPathNamesEnforcedAndMatchVerdict(t *testing.T) {
	self := requireLiveBoundary(t)

	cases := []struct {
		label string
		name  string
	}{
		{"braced_default", "a${x-1}b"},
		{"braced_home", "a${HOME}b"},
		{"braced_cmdsub", "a${x-$(echo 1)}9"},
		{"dollar", "a$b"},
		{"quote", `a"b`},
		{"backslash", `a\b`},
		{"newline", "a\nb"},
		{"square_brackets", "a[a]b"},
		{"parens", "a(a)b"},
	}

	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			t.Run("deny_below_allowed_folder", func(t *testing.T) {
				root := fspath.CanonicalPath(t.TempDir())
				deniedDir := filepath.Join(root, tc.name)
				testutil.FailErr(t, "mkdir denied", os.MkdirAll(deniedDir, 0o755))
				deniedFile := filepath.Join(deniedDir, "blocked.txt")
				allowedSibling := filepath.Join(root, "allowed.txt")

				c := confine.Confinement{
					Roots:     []string{root},
					ReadRoots: []string{deniedDir},
					Network:   confine.NetworkDeny,
				}
				b := confine.BoundaryOf(&c)
				if v := b.Filesystem.Verdict(confine.AccessWrite, deniedFile); v.Allowed {
					t.Fatalf("Verdict allowed write under denied %q: %+v", tc.name, v)
				}
				if v := b.Filesystem.Verdict(confine.AccessWrite, allowedSibling); !v.Allowed {
					t.Fatalf("Verdict refused sibling write outside %q: %+v", tc.name, v)
				}
				escapeAssertWriteRefused(t, self, c, deniedFile)
				escapeAssertWriteLands(t, self, c, allowedSibling)
			})

			t.Run("allow_subpath_below_denied_folder", func(t *testing.T) {
				root := fspath.CanonicalPath(t.TempDir())
				deniedParent := filepath.Join(root, "locked")
				allowedDir := filepath.Join(deniedParent, tc.name)
				testutil.FailErr(t, "mkdir allowed", os.MkdirAll(allowedDir, 0o755))
				allowedFile := filepath.Join(allowedDir, "ok.txt")
				deniedSibling := filepath.Join(deniedParent, "blocked.txt")

				c := confine.Confinement{
					Roots:             []string{root},
					ReadRoots:         []string{deniedParent},
					GrantedWriteRoots: []string{allowedDir},
					Network:           confine.NetworkDeny,
				}
				b := confine.BoundaryOf(&c)
				if v := b.Filesystem.Verdict(confine.AccessWrite, allowedFile); !v.Allowed {
					t.Fatalf("Verdict refused write under allowed %q: %+v", tc.name, v)
				}
				if v := b.Filesystem.Verdict(confine.AccessWrite, deniedSibling); v.Allowed {
					t.Fatalf("Verdict allowed write in denied parent beside %q: %+v", tc.name, v)
				}
				escapeAssertWriteLands(t, self, c, allowedFile)
				escapeAssertWriteRefused(t, self, c, deniedSibling)
			})

			t.Run("allow_literal_below_denied_folder", func(t *testing.T) {
				root := fspath.CanonicalPath(t.TempDir())
				deniedParent := filepath.Join(root, "locked")
				testutil.FailErr(t, "mkdir denied parent", os.MkdirAll(deniedParent, 0o755))
				allowedFile := filepath.Join(deniedParent, tc.name)
				testutil.FailErr(t, "seed allowed file", os.WriteFile(allowedFile, []byte("before"), 0o644))
				deniedSibling := filepath.Join(deniedParent, "blocked.txt")

				c := confine.Confinement{
					Roots:        []string{root},
					ReadRoots:    []string{deniedParent},
					GrantedPaths: confine.GrantedPathSet{WriteFiles: []string{allowedFile}},
					Network:      confine.NetworkDeny,
				}
				b := confine.BoundaryOf(&c)
				if v := b.Filesystem.Verdict(confine.AccessWrite, allowedFile); !v.Allowed {
					t.Fatalf("Verdict refused write to allowed file %q: %+v", tc.name, v)
				}
				if v := b.Filesystem.Verdict(confine.AccessWrite, deniedSibling); v.Allowed {
					t.Fatalf("Verdict allowed write to denied sibling beside %q: %+v", tc.name, v)
				}
				if code, out := confinedRun(t, self, c, "/bin/sh", "-c", `printf after > "$1"`, "_", allowedFile); code != 0 {
					t.Fatalf("confined write to allowed literal %q failed: exit=%d out=%s", tc.name, code, out)
				}
				got, err := os.ReadFile(allowedFile)
				testutil.FailErr(t, "read updated literal", err)
				if string(got) != "after" {
					t.Fatalf("literal file content = %q, want %q", string(got), "after")
				}
				escapeAssertWriteRefused(t, self, c, deniedSibling)
			})
		})
	}
}
