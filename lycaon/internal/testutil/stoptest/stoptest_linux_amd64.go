package stoptest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

// Operation changes durable state from Before to Decided, or reports an error and leaves Before.
// Everything it reads and writes lies in the folder it is given.
type Operation[App any, State comparable] struct {
	// Prepare fills an empty folder.
	Prepare func(t *testing.T, dir string)
	// Open is the application over the folder. What it registers with t is closed by the test,
	// and not at all when the process ends.
	Open func(t *testing.T, dir string) App
	// Run is the operation. It runs in a process of its own.
	Run func(App) error
	// Start is what the application does with leftovers when it starts.
	Start func(App) error
	// Observe reads what a user finds.
	Observe func(t *testing.T, app App) State

	Before, Decided State
}

const (
	childFolder = "PW_STOPTEST_FOLDER"
	exitRefused = 3
	mostSteps   = 5000
	starts      = 2
)

// EachStep ends the process before every change the operation makes to a file, starts the
// application again, and requires Before or Decided, the same after each further start.
//
// The operation's process runs the calling test again: what comes before EachStep runs there too.
func EachStep[App any, State comparable](t *testing.T, op Operation[App, State]) {
	t.Helper()
	if dir := os.Getenv(childFolder); dir != "" {
		runOperation(t, op, dir)
	}
	base := t.TempDir()
	dir, prepared := filepath.Join(base, "folder"), filepath.Join(base, "prepared")
	testutil.FailErr(t, "create folder", os.Mkdir(dir, 0o700))
	t.Run("prepare", func(t *testing.T) { op.Prepare(t, dir) })
	copyFolder(t, dir, prepared)
	t.Run("prepared", func(t *testing.T) {
		if got := op.Observe(t, op.Open(t, dir)); got != op.Before {
			t.Fatalf("the prepared folder holds %+v, want %+v", got, op.Before)
		}
	})
	for step, finished := 0, false; !finished && !t.Failed(); step++ {
		if step == mostSteps {
			t.Fatal("the operation did not finish")
		}
		testutil.FailErr(t, "clear folder", os.RemoveAll(dir))
		copyFolder(t, prepared, dir)
		end := runUntil(t, dir, step)
		finished = end.stoppedAt == ""
		name, when, want := fmt.Sprintf("step %d", step), "stopped before "+end.stoppedAt, []State{op.Before, op.Decided}
		if finished {
			name, when, want = "finished", "finished", []State{op.Decided}
			if end.refused {
				want = []State{op.Before}
			}
			t.Logf("%d steps, refused = %t", step, end.refused)
		}
		t.Run(name, func(t *testing.T) { checkStarts(t, op, dir, when, want, finished) })
	}
}

func checkStarts[App any, State comparable](t *testing.T, op Operation[App, State], dir, when string, want []State, asReturned bool) {
	t.Helper()
	check := func(t *testing.T, when string, got State) {
		t.Helper()
		for _, state := range want {
			if got == state {
				want = []State{state}
				return
			}
		}
		t.Fatalf("%s: found %+v, want one of %+v", when, got, want)
	}
	if asReturned {
		t.Run("returned", func(t *testing.T) { check(t, when, op.Observe(t, op.Open(t, dir))) })
	}
	for start := 1; start <= starts; start++ {
		t.Run(fmt.Sprintf("start %d", start), func(t *testing.T) {
			app := op.Open(t, dir)
			testutil.FailErr(t, when+", start again", op.Start(app))
			check(t, fmt.Sprintf("%s, start %d", when, start), op.Observe(t, app))
		})
	}
}

func runOperation[App any, State comparable](t *testing.T, op Operation[App, State], dir string) {
	app := op.Open(t, dir)
	mark(markBegin)
	err := op.Run(app)
	mark(markEnd)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(exitRefused)
	}
	os.Exit(0)
}

type ending struct {
	// stoppedAt names the change before which the process ended; empty if the operation returned.
	stoppedAt string
	refused   bool
}

func runUntil(t *testing.T, dir string, step int) ending {
	t.Helper()
	var name []string
	for part := range strings.SplitSeq(t.Name(), "/") {
		name = append(name, "^"+regexp.QuoteMeta(part)+"$")
	}
	output, err := os.CreateTemp(filepath.Dir(dir), "output")
	testutil.FailErr(t, "create output file", err)
	defer func() { _ = output.Close() }()
	cmd := exec.Command(os.Args[0], "-test.run="+strings.Join(name, "/"))
	cmd.Env = append(os.Environ(), childFolder+"="+dir)
	cmd.Stdout, cmd.Stderr = output, output
	stoppedAt, status, err := trace(cmd, step)
	testutil.FailErr(t, "trace the operation", err)
	if stoppedAt != "" {
		return ending{stoppedAt: stoppedAt}
	}
	if !status.Exited() || (status.ExitStatus() != 0 && status.ExitStatus() != exitRefused) {
		raw, _ := os.ReadFile(output.Name())
		t.Fatalf("the operation's process ended with %#x:\n%s", uint32(status), raw)
	}
	return ending{refused: status.ExitStatus() == exitRefused}
}

// copyFolder keeps modes, links, and attributes.
func copyFolder(t *testing.T, from, to string) {
	t.Helper()
	out, err := exec.Command("cp", "-a", "--", from, to).CombinedOutput()
	if err != nil {
		t.Fatalf("copy folder: %v\n%s", err, out)
	}
}

// The operation's process marks its begin and end by closing descriptors that cannot exist.
const (
	markBegin = 0x5057_0001
	markEnd   = 0x5057_0002
)

func mark(fd uintptr) { _, _, _ = unix.Syscall(unix.SYS_CLOSE, fd, 0, 0) }
