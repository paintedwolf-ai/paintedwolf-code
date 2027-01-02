package native

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythondocuments/documentstest"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

// fileStep is one file operation of a program: "mv a b", "write a text",
// "read a", "probe a" (open a path that is not there), "rm a", "mkdir a" or
// "rmdir a".
type fileStep string

// runOnDisk performs the step directly and is the reference for what the
// program expects to find afterwards.
func (s fileStep) runOnDisk(dir string) error {
	word := strings.Fields(string(s))
	at := func(i int) string { return filepath.Join(dir, filepath.FromSlash(word[i])) }
	switch word[0] {
	case "mv":
		if info, err := os.Lstat(at(2)); err == nil && info.IsDir() {
			return fs.ErrExist
		}
		return os.Rename(at(1), at(2))
	case "write":
		return os.WriteFile(at(1), []byte(word[2]), 0o644)
	case "read":
		_, err := os.ReadFile(at(1))
		return err
	case "probe":
		if _, err := os.Lstat(at(1)); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("probe %s: want a missing path, got %w", word[1], err)
		}
		return nil
	case "mkdir":
		return os.Mkdir(at(1), 0o755)
	case "rm":
		if info, err := os.Lstat(at(1)); err != nil || info.IsDir() {
			return fs.ErrInvalid
		}
		return os.Remove(at(1))
	case "rmdir":
		if info, err := os.Lstat(at(1)); err != nil || !info.IsDir() {
			return fs.ErrInvalid
		}
		return os.Remove(at(1))
	}
	return fmt.Errorf("unknown step %q", s)
}

func (s fileStep) runInProgram(ctx context.Context, overlay *pythondocuments.OverlayAdapter) error {
	word := strings.Fields(string(s))
	open := func(flags pythonruntime.OpenFlags) (pythonruntime.GuestFile, pythonruntime.Errno) {
		return overlay.Open(ctx, pythonruntime.OpenRequest{Path: word[1], Flags: flags})
	}
	errno := pythonruntime.ErrnoSuccess
	switch word[0] {
	case "mv":
		errno = overlay.Rename(ctx, word[1], word[2])
	case "write":
		f, openErrno := open(pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate)
		if errno = openErrno; errno == pythonruntime.ErrnoSuccess {
			_, errno = f.Write([]byte(word[2]))
			_ = f.Close()
		}
	case "read":
		f, openErrno := open(pythonruntime.OpenRead)
		if errno = openErrno; errno == pythonruntime.ErrnoSuccess {
			_ = f.Close()
		}
	case "probe":
		if _, errno = open(pythonruntime.OpenRead); errno == pythonruntime.ErrnoENOENT {
			errno = pythonruntime.ErrnoSuccess
		}
	case "mkdir":
		errno = overlay.Mkdir(ctx, word[1], 0o755)
	case "rm":
		errno = overlay.Unlink(ctx, word[1])
	case "rmdir":
		errno = overlay.Rmdir(ctx, word[1])
	}
	if errno != pythonruntime.ErrnoSuccess {
		return fmt.Errorf("%s: %w", s, errno)
	}
	return nil
}

func publishAll(ctx context.Context, overlay *pythondocuments.OverlayAdapter) error {
	_, err := documentstest.Publish(ctx, overlay)
	return err
}

func treeOf(t *testing.T, dir string) string {
	t.Helper()
	var out []string
	testutil.FailErr(t, "walk", filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if e.IsDir() {
			out = append(out, filepath.ToSlash(rel)+"/")
			return nil
		}
		body, err := os.ReadFile(p)
		out = append(out, filepath.ToSlash(rel)+"="+string(body))
		return err
	}))
	return strings.Join(out, "\n")
}

func seedOrderTree(t *testing.T, dir string) {
	t.Helper()
	for _, sub := range []string{"d/sub", "src"} {
		testutil.FailErr(t, "seed folder", os.MkdirAll(filepath.Join(dir, sub), 0o755))
	}
	for _, rel := range []string{"a", "b", "d/a", "d/b", "d/sub/f", "src/a", "src/c"} {
		testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(dir, rel), []byte("first-"+strings.ReplaceAll(rel, "/", "-")), 0o644))
	}
}

func TestPythonMutationDoorLandsFolderChangesInAnyOrder(t *testing.T) {
	for name, program := range map[string]string{
		"read, rename away, recreate, write":      "read d/a; mv d old; mkdir d; write d/a new",
		"rename away, recreate, write":            "mv d old; mkdir d; write d/a new",
		"swap in a folder, rename its file":       "read d/a; mv d old; mv src d; mv d/a d/z",
		"swap in a folder, move its file out":     "read d/a; mv d old; mv src d; mv d/a out",
		"swap in a folder, write the file read":   "read d/a; mv d old; mv src d; write d/a new",
		"swap in a folder, write in both":         "mv d old; mv src d; write d/a new; write old/a newer",
		"swap in a folder, delete its file":       "read d/a; mv d old; mv src d; rm d/a",
		"look for the target, then rename":        "probe new/a; mv d new; mv new/a new/z",
		"file there and back":                     "mv a t; mv t a",
		"file there, changed, back":               "mv a t; write t new; mv t a",
		"folder there, changed inside, back":      "mv d t; write t/a new; write t/n more; mv t d",
		"take a vacated name, then move on":       "mv a t; mv b a; mv a c",
		"take a vacated name, then delete":        "mv a t; mv b a; rm a",
		"rename a folder, empty it, remove it":    "mv d t; mv t/a out; rm t/b; rm t/sub/f; rmdir t/sub; rmdir t",
		"rebuild a folder, delete the old one":    "mv d old; mkdir d; write d/a new; rm old/a; rm old/b; rm old/sub/f; rmdir old/sub; rmdir old",
		"swap in a folder, delete the old one":    "mv d old; mv src d; rm old/a; rm old/b; rm old/sub/f; rmdir old/sub; rmdir old",
		"new file in a renamed folder, moved out": "mv d e; write e/tmp new; mv e/tmp a",
		"rename a folder and its subfolder":       "mv d e; mv e/sub e/sub2; write e/sub2/f new",
		"move out, rename folder, refill":         "mv d/a x; mv d e; mv src d; write d/a new; mv x y",
		"move into a new folder, rename it":       "mkdir n; mv a n/a; mv n m; write m/a new",
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			dir, _, _, _, overlay := newPythonEditCaptureHarness(t)
			want := t.TempDir()
			seedOrderTree(t, dir)
			seedOrderTree(t, want)
			for _, part := range strings.Split(program, "; ") {
				step := fileStep(part)
				testutil.FailErr(t, "reference "+part, step.runOnDisk(want))
				testutil.FailErr(t, "program", step.runInProgram(ctx, overlay))
			}
			if err := errors.Join(overlay.Preflight(ctx), publishAll(ctx, overlay)); err != nil {
				t.Errorf("settle: %v", err)
			}
			if got, want := treeOf(t, dir), treeOf(t, want); got != want {
				t.Fatalf("on disk:\n%s\n\nthe program left:\n%s", got, want)
			}
		})
	}
}

// Programs made of random valid steps must leave on disk what the same steps
// leave when they run directly. The seeds are fixed; a failure prints the steps.
func TestPythonMutationDoorLandsRandomProgramsInFull(t *testing.T) {
	places := []string{"a", "b", "t", "d", "src", "old", "d/a", "d/b", "d/sub", "d/sub/f", "src/a", "src/c", "old/a", "old/sub", "t/a"}
	ctx := context.Background()
	failed := 0
	for seed := int64(1); seed <= 300 && failed < 5; seed++ {
		dir, _, _, _, overlay := newPythonEditCaptureHarness(t)
		want := t.TempDir()
		seedOrderTree(t, dir)
		seedOrderTree(t, want)
		rng := rand.New(rand.NewSource(seed))
		place := func() string { return places[rng.Intn(len(places))] }
		var steps []string
		for tries := 0; len(steps) < 8 && tries < 200; tries++ {
			var step fileStep
			switch rng.Intn(10) {
			case 0, 1, 2, 3:
				from, to := place(), place()
				if from == to {
					continue
				}
				step = fileStep("mv " + from + " " + to)
			case 4, 5:
				step = fileStep(fmt.Sprintf("write %s v%d", place(), tries))
			case 6:
				step = fileStep("read " + place())
			case 7:
				step = fileStep("rm " + place())
			case 8:
				step = fileStep("mkdir " + place())
			case 9:
				step = fileStep("rmdir " + place())
			}
			if step.runOnDisk(want) != nil {
				continue
			}
			steps = append(steps, string(step))
			if err := step.runInProgram(ctx, overlay); err != nil {
				t.Errorf("seed %d: %s: %v", seed, strings.Join(steps, "; "), err)
				failed++
				break
			}
		}
		if err := errors.Join(overlay.Preflight(ctx), publishAll(ctx, overlay)); err != nil {
			t.Errorf("seed %d: %s: settle: %v", seed, strings.Join(steps, "; "), err)
			failed++
			continue
		}
		if got, want := treeOf(t, dir), treeOf(t, want); got != want {
			t.Errorf("seed %d: %s\non disk:\n%s\n\nthe program left:\n%s", seed, strings.Join(steps, "; "), got, want)
			failed++
		}
	}
}
