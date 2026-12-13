package denialprobe

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func serveSteps(t *testing.T, steps ...Step) []Result {
	t.Helper()
	arg, err := Encode(steps)
	testutil.FailErr(t, "encode steps", err)
	var out bytes.Buffer
	testutil.FailErr(t, "serve steps", Serve(arg, &out))
	var results []Result
	lines := bufio.NewScanner(&out)
	for lines.Scan() {
		var res Result
		testutil.FailErr(t, "decode result", json.Unmarshal(lines.Bytes(), &res))
		results = append(results, res)
	}
	return results
}

func TestReadEmptyAndOverwriteStepsPreserveDiskStateAndStages(t *testing.T) {
	dir := t.TempDir()

	emptyFile := filepath.Join(dir, "empty")
	testutil.FailErr(t, "seed empty", os.WriteFile(emptyFile, nil, 0o600))

	existingFile := filepath.Join(dir, "existing")
	const wantContent = "keep-intact\n"
	testutil.FailErr(t, "seed existing", os.WriteFile(existingFile, []byte(wantContent), 0o600))

	missingFile := filepath.Join(dir, "missing")

	// Reserve and immediately close a loopback listener to obtain a refused port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	testutil.FailErr(t, "listen ephemeral", err)
	closedPort := uint16(ln.Addr().(*net.TCPAddr).Port)
	testutil.FailErr(t, "close ephemeral", ln.Close())

	results := serveSteps(t,
		Step{Kind: ReadFile, Path: emptyFile},
		Step{Kind: OverwriteFile, Path: existingFile},
		Step{Kind: OverwriteFile, Path: missingFile},
		Step{Kind: Connect, Port: closedPort},
	)
	if len(results) != 4 {
		t.Fatalf("results = %+v, want 4", results)
	}

	// 1. Reading a real empty file treats EOF as success.
	if r := results[0]; !r.Succeeded() || r.Stage != "" {
		t.Fatalf("empty ReadFile = %+v, want success with empty stage", r)
	}

	// 2. OverwriteFile on an existing file succeeds without truncating it.
	if r := results[1]; !r.Succeeded() || r.Stage != "" {
		t.Fatalf("existing OverwriteFile = %+v, want success with empty stage", r)
	}
	gotBytes, err := os.ReadFile(existingFile)
	testutil.FailErr(t, "read existing after overwrite", err)
	if string(gotBytes) != wantContent {
		t.Fatalf("existing file content = %q, want %q", gotBytes, wantContent)
	}

	// 3. OverwriteFile on a missing file fails at StageOpen without creating it.
	if r := results[2]; r.Errno != int(syscall.ENOENT) || r.Stage != StageOpen || !r.Denied() {
		t.Fatalf("missing OverwriteFile = %+v, want ENOENT at StageOpen (Denied=true)", r)
	}
	if _, statErr := os.Lstat(missingFile); !os.IsNotExist(statErr) {
		t.Fatalf("missing OverwriteFile created file on disk: %v", statErr)
	}

	// 4. Connect to a closed port reports non-zero errno and is not a boundary denial.
	if r := results[3]; r.Succeeded() || r.Denied() || r.Stage != "" {
		t.Fatalf("closed-port Connect = %+v, want non-zero non-denied error", r)
	}
}

func TestCreateAndRemoveWithDistinguishesStagesAndChecksResidue(t *testing.T) {
	t.Run("missing parent fails at open stage", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "missing", ".pw-confinement-probe")
		stage, err := createAndRemoveWith(path, os.Remove, os.Lstat)
		if stage != StageOpen || !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("missing parent = (%q, %v), want (%q, ENOENT)", stage, err, StageOpen)
		}
	})

	t.Run("existing probe preserves exclusive create at open stage", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".pw-confinement-probe")
		testutil.FailErr(t, "seed existing", os.WriteFile(path, []byte("x"), 0o600))
		stage, err := createAndRemoveWith(path, os.Remove, os.Lstat)
		if stage != StageOpen || !errors.Is(err, syscall.EEXIST) {
			t.Fatalf("existing file = (%q, %v), want (%q, EEXIST)", stage, err, StageOpen)
		}
	})

	t.Run("remove ENOENT succeeds only when Lstat confirms no residue", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".pw-confinement-probe")
		stage, err := createAndRemoveWith(path, func(p string) error {
			// Simulate the performer already removing the probe file before a
			// restarted unlinkat returns ENOENT.
			if err := os.Remove(p); err != nil {
				return err
			}
			return &os.PathError{Op: "remove", Path: p, Err: syscall.ENOENT}
		}, os.Lstat)
		if stage != "" || err != nil {
			t.Fatalf("already-removed probe = (%q, %v), want (\"\", nil)", stage, err)
		}
		if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
			t.Fatalf("probe left residue: %v", statErr)
		}
	})

	t.Run("remove ENOENT fails at remove stage if residue remains", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".pw-confinement-probe")
		stage, err := createAndRemoveWith(path, func(p string) error {
			return &os.PathError{Op: "remove", Path: p, Err: syscall.ENOENT}
		}, os.Lstat)
		if stage != StageRemove || !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("residue with ENOENT = (%q, %v), want (%q, ENOENT)", stage, err, StageRemove)
		}
		if _, statErr := os.Lstat(path); statErr != nil {
			t.Fatalf("expected residue to exist during test: %v", statErr)
		}
		_ = os.Remove(path)
	})

	t.Run("remove non-ENOENT fails at remove stage", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".pw-confinement-probe")
		stage, err := createAndRemoveWith(path, func(p string) error {
			return &os.PathError{Op: "remove", Path: p, Err: syscall.EACCES}
		}, os.Lstat)
		if stage != StageRemove || !errors.Is(err, syscall.EACCES) {
			t.Fatalf("remove EACCES = (%q, %v), want (%q, EACCES)", stage, err, StageRemove)
		}
		_ = os.Remove(path)
	})

	t.Run("post-open failures never count as boundary denials", func(t *testing.T) {
		for _, stage := range []string{StageWrite, StageClose, StageRemove} {
			res := Result{Step: Step{Kind: CreateFile, Path: "/p"}, Errno: int(syscall.ENOENT), Stage: stage}
			if res.Denied() {
				t.Fatalf("stage %q with ENOENT wrongly counted as Denied", stage)
			}
		}
		openDenied := Result{Step: Step{Kind: CreateFile, Path: "/p"}, Errno: int(syscall.ENOENT), Stage: StageOpen}
		if !openDenied.Denied() {
			t.Fatal("open stage ENOENT should count as Denied")
		}
	})
}
