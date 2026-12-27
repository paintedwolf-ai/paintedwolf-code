package commands

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func seedLoopTestFiles(t *testing.T, dir string) {
	t.Helper()
	files := map[string]string{
		"a_test.go": "package sample\n\nfunc TestAlpha(t *testing.T) {}\n",
		"b_test.go": "package sample\n\nfunc TestBeta(t *testing.T) {}\n",
		"c_test.go": "package sample\n\nfunc TestGamma(t *testing.T) {}\n",
	}
	for name, content := range files {
		testutil.FailErr(t, "seed "+name, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}
}

func TestCommandProgramLoopKeepsInput(t *testing.T) {
	p := newProgramHost(t)

	t.Run("native command in pipeline loop", func(t *testing.T) {
		s := p.program(t, `find . -name '*_test.go' | sort | while read -r f; do echo "== $f"; grep -n "^func Test" "$f"; done`, "")
		seedLoopTestFiles(t, s.dir)
		testutil.FailErr(t, "prompt", s.prompt(t.Context()))
		want := "== ./a_test.go\n3:func TestAlpha(t *testing.T) {}\n== ./b_test.go\n3:func TestBeta(t *testing.T) {}\n== ./c_test.go\n3:func TestGamma(t *testing.T) {}\n"
		if result := s.outcome(t, "program-1"); result.State != "completed" || result.Status != 0 || result.Stdout != want {
			t.Fatalf("outcome = %+v, want stdout %q", result, want)
		}
	})

	t.Run("loop in brace group", func(t *testing.T) {
		s := p.program(t, `find . -name '*_test.go' | sort | { while read -r f; do grep -n "^func Test" "$f"; done; echo "done"; }`, "")
		seedLoopTestFiles(t, s.dir)
		testutil.FailErr(t, "prompt", s.prompt(t.Context()))
		want := "3:func TestAlpha(t *testing.T) {}\n3:func TestBeta(t *testing.T) {}\n3:func TestGamma(t *testing.T) {}\ndone\n"
		if result := s.outcome(t, "program-1"); result.State != "completed" || result.Status != 0 || result.Stdout != want {
			t.Fatalf("outcome = %+v, want stdout %q", result, want)
		}
	})

	t.Run("loop in function", func(t *testing.T) {
		s := p.program(t, `scan() { while read -r f; do grep -n "^func Test" "$f"; done; }; find . -name '*_test.go' | sort | scan`, "")
		seedLoopTestFiles(t, s.dir)
		testutil.FailErr(t, "prompt", s.prompt(t.Context()))
		want := "3:func TestAlpha(t *testing.T) {}\n3:func TestBeta(t *testing.T) {}\n3:func TestGamma(t *testing.T) {}\n"
		if result := s.outcome(t, "program-1"); result.State != "completed" || result.Status != 0 || result.Stdout != want {
			t.Fatalf("outcome = %+v, want stdout %q", result, want)
		}
	})

	t.Run("loop in subshell", func(t *testing.T) {
		s := p.program(t, `find . -name '*_test.go' | sort | ( while read -r f; do grep -n "^func Test" "$f"; done )`, "")
		seedLoopTestFiles(t, s.dir)
		testutil.FailErr(t, "prompt", s.prompt(t.Context()))
		want := "3:func TestAlpha(t *testing.T) {}\n3:func TestBeta(t *testing.T) {}\n3:func TestGamma(t *testing.T) {}\n"
		if result := s.outcome(t, "program-1"); result.State != "completed" || result.Status != 0 || result.Stdout != want {
			t.Fatalf("outcome = %+v, want stdout %q", result, want)
		}
	})

	t.Run("loop in process substitution", func(t *testing.T) {
		s := p.program(t, `find . -name '*_test.go' | sort > >(while read -r f; do grep -n "^func Test" "$f"; done > procsubst.txt)`, "")
		seedLoopTestFiles(t, s.dir)
		testutil.FailErr(t, "prompt", s.prompt(t.Context()))
		if result := s.outcome(t, "program-1"); result.State != "completed" || result.Status != 0 {
			t.Fatalf("outcome = %+v", result)
		}
		got, err := os.ReadFile(filepath.Join(s.dir, "procsubst.txt"))
		testutil.FailErr(t, "read procsubst.txt", err)
		want := "3:func TestAlpha(t *testing.T) {}\n3:func TestBeta(t *testing.T) {}\n3:func TestGamma(t *testing.T) {}\n"
		if string(got) != want {
			t.Fatalf("procsubst.txt = %q, want %q", string(got), want)
		}
	})

	t.Run("loop writes one file per line", func(t *testing.T) {
		s := p.program(t, `mkdir -p copied; find . -name '*_test.go' | sort | while read -r f; do cp "$f" "copied/$(basename "$f")"; done`, "")
		seedLoopTestFiles(t, s.dir)
		testutil.FailErr(t, "prompt", s.prompt(t.Context()))
		if result := s.outcome(t, "program-1"); result.State != "completed" || result.Status != 0 {
			t.Fatalf("outcome = %+v", result)
		}
		for _, name := range []string{"a_test.go", "b_test.go", "c_test.go"} {
			src, err := os.ReadFile(filepath.Join(s.dir, name))
			testutil.FailErr(t, "read source "+name, err)
			dst, err := os.ReadFile(filepath.Join(s.dir, "copied", name))
			testutil.FailErr(t, "read copied "+name, err)
			if string(dst) != string(src) {
				t.Fatalf("copied/%s = %q, want %q", name, string(dst), string(src))
			}
		}
	})

	t.Run("early consumer still stops producer", func(t *testing.T) {
		s := p.program(t, `while true; do echo y; done | head -n 1`, "")
		testutil.FailErr(t, "prompt", s.prompt(t.Context()))
		if result := s.outcome(t, "program-1"); result.State != "completed" || result.Status != 0 || result.Stdout != "y\n" {
			t.Fatalf("outcome = %+v, want stdout %q", result, "y\n")
		}
	})

	t.Run("external program that never reads keeps remaining lines", func(t *testing.T) {
		s := p.program(t, `printf 'one\ntwo\nthree\n' | while read -r f; do sh -c 'exit 0'; printf '%s\n' "$f"; done`, "")
		testutil.FailErr(t, "prompt", s.prompt(t.Context()))
		want := "one\ntwo\nthree\n"
		if result := s.outcome(t, "program-1"); result.State != "completed" || result.Status != 0 || result.Stdout != want {
			t.Fatalf("outcome = %+v, want stdout %q", result, want)
		}
	})

	t.Run("external program that reads one line leaves the rest", func(t *testing.T) {
		s := p.program(t, `printf 'a\nb\nc\nd\n' | while read -r f; do printf 'loop:%s\n' "$f"; sh -c 'IFS= read -r next; printf "ext:%s\n" "$next"'; done`, "")
		testutil.FailErr(t, "prompt", s.prompt(t.Context()))
		want := "loop:a\next:b\nloop:c\next:d\n"
		if result := s.outcome(t, "program-1"); result.State != "completed" || result.Status != 0 || result.Stdout != want {
			t.Fatalf("outcome = %+v, want stdout %q", result, want)
		}
	})

	t.Run("external program that reads everything ends the loop", func(t *testing.T) {
		s := p.program(t, `printf 'a\nb\nc\n' | while read -r f; do printf 'loop:%s\n' "$f"; sh -c 'cat'; done`, "")
		testutil.FailErr(t, "prompt", s.prompt(t.Context()))
		want := "loop:a\nb\nc\n"
		if result := s.outcome(t, "program-1"); result.State != "completed" || result.Status != 0 || result.Stdout != want {
			t.Fatalf("outcome = %+v, want stdout %q", result, want)
		}
	})

	t.Run("external program with more than 64 KiB of names", func(t *testing.T) {
		s := p.program(t, `cat names.txt | { count=0; while read -r name; do if [ "$count" -eq 0 ] || [ "$count" -eq 1200 ] || [ "$count" -eq 2499 ]; then sh -c 'exit 0'; fi; count=$((count + 1)); last="$name"; done; printf '%d:%s\n' "$count" "$last"; }`, "")
		var buf strings.Builder
		for i := 1; i <= 2500; i++ {
			fmt.Fprintf(&buf, "entry_%04d_0123456789abcdef.txt\n", i)
		}
		if buf.Len() <= 64<<10 {
			t.Fatalf("fixture size %d must exceed 64 KiB", buf.Len())
		}
		testutil.FailErr(t, "seed names.txt", os.WriteFile(filepath.Join(s.dir, "names.txt"), []byte(buf.String()), 0o644))
		testutil.FailErr(t, "prompt", s.prompt(t.Context()))
		want := "2500:entry_2500_0123456789abcdef.txt\n"
		if result := s.outcome(t, "program-1"); result.State != "completed" || result.Status != 0 || result.Stdout != want {
			t.Fatalf("outcome = %+v, want stdout %q", result, want)
		}
	})

	t.Run("redirected file with external program keeps remaining lines", func(t *testing.T) {
		s := p.program(t, `while read -r f; do sh -c 'exit 0'; printf '%s\n' "$f"; done < names.txt`, "")
		testutil.FailErr(t, "seed names.txt", os.WriteFile(filepath.Join(s.dir, "names.txt"), []byte("alpha\nbeta\ngamma\n"), 0o644))
		testutil.FailErr(t, "prompt", s.prompt(t.Context()))
		want := "alpha\nbeta\ngamma\n"
		if result := s.outcome(t, "program-1"); result.State != "completed" || result.Status != 0 || result.Stdout != want {
			t.Fatalf("outcome = %+v, want stdout %q", result, want)
		}
	})

	t.Run("external program exits promptly while producer is silent", func(t *testing.T) {
		s := p.program(t, `sleep 30 | sh -c 'exit 0'`, "")
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		testutil.FailErr(t, "prompt", s.prompt(ctx))
		if result := s.outcome(t, "program-1"); result.State != "completed" || result.Status != 0 {
			t.Fatalf("outcome = %+v", result)
		}
	})

	t.Run("cancel in the middle stops copier and producer promptly", func(t *testing.T) {
		s := p.program(t, `( printf 'first\n'; sleep 30 ) | while read -r f; do sh -c 'printf ok > ready.txt'; printf '%s\n' "$f"; done`, "")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- s.prompt(ctx) }()
		readyPath := filepath.Join(s.dir, "ready.txt")
		testutil.WaitFor(t, "first iteration writes ready.txt", func() bool {
			_, err := os.Stat(readyPath)
			return err == nil
		})
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("prompt did not return promptly after cancel")
		}
	})
}
