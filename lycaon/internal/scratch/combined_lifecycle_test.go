package scratch_test

import (
	"errors"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReclaimRespectsDatabaseHoldsAndPublishedOutputs(t *testing.T) {
	f := scratch.New(t.TempDir())
	busy := errors.New("database lease in use")
	held, completed := true, false
	testutil.FailErr(t, "bind private database", f.BindDatabases(t.Context(), nil, func(id string) (func(bool) error, error) {
		if id != "chat" {
			t.Fatalf("wrong directory: %q", id)
		}
		if held {
			return nil, busy
		}
		return func(success bool) error { completed = success; return nil }, nil
	}))
	dirs, err := f.Ensure("chat")
	testutil.FailErr(t, "session folders", err)
	testutil.FailErr(t, "private folder", f.CreateDatabase("chat"))
	save := func(dir string, body string) string {
		t.Helper()
		file, err := os.CreateTemp(dir, "witness")
		testutil.FailErr(t, "create witness", err)
		_, err = file.WriteString(body)
		testutil.FailErr(t, "write witness", err)
		testutil.FailErr(t, "close witness", file.Close())
		return file.Name()
	}
	owned := []string{save(dirs.Scratch, "s"), save(dirs.ExportMeta, "mm"), save(dirs.Database, "ddd")}
	published := save(dirs.Output, "retained")
	present, n, err := f.Inventory(t.Context())
	if err != nil || !present || n != 6 {
		t.Fatal("mixed inventory", n, err)
	}
	hold := func(string) (func(), bool) { return func() {}, true }
	if _, err := f.Reclaim(t.Context(), hold); !errors.Is(err, busy) || completed {
		t.Fatal("crossed live lease", err)
	}
	for _, path := range owned {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("early removal %s: %v", path, err)
		}
	}
	held = false
	_, err = f.Reclaim(t.Context(), hold)
	testutil.FailErr(t, "clear released work", err)
	for _, path := range owned {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("retained %s: %v", path, err)
		}
	}
	if data, err := os.ReadFile(published); !completed || err != nil || string(data) != "retained" {
		t.Fatal("output lost or release not committed", err)
	}
	testutil.FailErr(t, "clear session", f.Remove("chat"))
	if _, err := os.Stat(published); !os.IsNotExist(err) {
		t.Fatal("output survived session disposal", err)
	}
}
