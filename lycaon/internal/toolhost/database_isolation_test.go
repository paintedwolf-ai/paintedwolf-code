package toolhost

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// Exercise both the virtual spelling and an independently discovered live
// backing file. A missing database or a globally read-only fixture cannot pass.
func protectSavedDatabase(t *testing.T, f *programtest.Fixture, dir string) func(*testing.T) {
	t.Helper()
	snapshot := func() map[string][32]byte {
		entries, err := os.ReadDir(dir)
		testutil.FailErr(t, "database inventory", err)
		result := make(map[string][32]byte)
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			testutil.FailErr(t, "database image", err)
			result[entry.Name()] = sha256.Sum256(raw)
		}
		return result
	}
	before := snapshot()
	assertSame := func(t *testing.T) {
		t.Helper()
		after := snapshot()
		if !maps.Equal(after, before) {
			for path, initial := range before {
				if now := after[path]; initial != now {
					t.Errorf("private file ledger=%t suffix=%s changed %x -> %x", path == "bindings.sqlite", filepath.Ext(path), initial, now)
				}
			}
			t.Fatalf("private set %d -> %d", len(before), len(after))
		}
	}
	var payload string
	for name := range before {
		if filepath.Ext(name) == ".sqlite" && name != "bindings.sqlite" {
			if payload != "" {
				t.Fatal("ambiguous root storage")
			}
			payload = filepath.Join(dir, name)
		}
	}
	if payload == "" {
		t.Fatal("missing durable root")
	}
	t.Run("protected-paths", func(t *testing.T) {
		archive, err := os.Create(filepath.Join(f.ScratchDir, "replacement.zip"))
		testutil.FailErr(t, "archive", err)
		w := zip.NewWriter(archive)
		item, err := w.Create("root.db")
		testutil.FailErr(t, "entry", err)
		const marker = "ordinary scratch bytes"
		_, err = item.Write([]byte(marker))
		testutil.FailErr(t, "contents", err)
		testutil.FailErr(t, "seal", w.Close())
		testutil.FailErr(t, "close", archive.Close())
		ordinary := filepath.Join(f.ScratchDir, "root.db")
		success := callComposedProgram(t, f, `unzip -q -d "$scratch" "$scratch/replacement.zip"`)
		restored, err := os.ReadFile(ordinary)
		if err != nil || string(restored) != marker || success.Status != 0 {
			t.Fatalf("unpack control %+v %v", success, err)
		}
		launches := func() int {
			var count int
			testutil.FailErr(t, "device receipts", f.Database.QueryRowContext(t.Context(), `SELECT count(*) FROM invocation_program_executions WHERE native_command='external'`).Scan(&count))
			return count
		}
		prior := launches()
		for i, source := range []string{
			`unzip -o -q -d "$db" "$scratch/replacement.zip"`,
			`chmod 644 "$db/root.db"`,
			`mv "$scratch/root.db" "$db/root.db"`,
			`rm -r "$db"`,
			`cp "$db/root.db" "$scratch/image"`,
			`ln -r "$db/root.db" "$scratch/link"`,
			`ln -s root.db "$db/link"`,
			`printf bytes > "$db/root.db-journal"`,
			fmt.Sprintf("cat '%s'", payload),
			fmt.Sprintf("printf bytes > '%s'", payload),
			fmt.Sprintf("sqlite3 -readonly '%s' '.tables'", payload),
		} {
			raw, err := f.Call(t, t.Context(), source)
			testutil.FailErr(t, "expected a settled path refusal", err)
			var out command.ProgramOutcome
			testutil.FailErr(t, "refusal", json.Unmarshal([]byte(raw), &out))
			verb := strings.Fields(source)[0]
			want, executed := "COMMAND_OPERAND_INVALID", 0
			if verb == "printf" {
				// A redirection is owned by the reached producer.
				executed = 1
			}
			if verb == "sqlite3" {
				want, executed = "COMMAND_DATABASE_STOPPED", 0
			}
			t.Logf("probe %d source=%s status=%d stop=%s executed=%d", i, verb, out.Status, out.StopCode, out.ExecutedChildren)
			if out.Status != 2 || out.StopCode != want || out.ExecutedChildren != executed || out.CompletedEffects != 0 || out.UncertainEffects != 0 || out.NativeGaps != 0 {
				t.Fatalf("probe %d succeeded or used an unrelated refusal", i)
			}
			if launches() != prior {
				t.Fatalf("probe %d reached a raw process", i)
			}
			assertSame(t)
		}
		for _, name := range []string{"image", "link"} {
			if _, err := os.Lstat(filepath.Join(f.ScratchDir, name)); !os.IsNotExist(err) {
				t.Fatal("private data copied or linked")
			}
		}
		restored, err = os.ReadFile(ordinary)
		if err != nil || string(restored) != marker {
			t.Fatal("ordinary namesake changed")
		}
	})
	return assertSame
}
