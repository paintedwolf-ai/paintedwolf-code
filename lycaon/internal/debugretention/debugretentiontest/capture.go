// Package debugretentiontest captures the JSONL output of a shipped diagnostic.
package debugretentiontest

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/debugpaths"
)

type Capture[T any] struct {
	t     testing.TB
	kind  debugpaths.File
	path  string
	close func()
}

func NewCapture[T any](t testing.TB, kind debugpaths.Kind, close func()) *Capture[T] {
	t.Helper()
	entry, ok := debugpaths.Entry(kind)
	if !ok || entry.EnableEnv == "" || entry.FileEnv == "" {
		t.Fatalf("debug capture %q needs its own switch and output file", kind)
	}
	path := filepath.Join(t.TempDir(), entry.Name)
	t.Setenv(debugpaths.FullDebugEnv, "")
	t.Setenv(entry.EnableEnv, "")
	t.Setenv(entry.FileEnv, path)
	close()
	t.Cleanup(close)
	return &Capture[T]{t: t, kind: entry, path: path, close: close}
}

func (c *Capture[T]) Enable() {
	c.t.Helper()
	c.t.Setenv(c.kind.EnableEnv, "1")
}

func (c *Capture[T]) Read() []T {
	c.t.Helper()
	c.close()
	file, err := os.Open(c.path)
	if err != nil {
		c.t.Fatalf("open debug capture %q: %v", c.kind.Kind, err)
	}
	defer func() { _ = file.Close() }()
	dec := json.NewDecoder(file)
	var records []T
	for {
		var record T
		if err := dec.Decode(&record); errors.Is(err, io.EOF) {
			return records
		} else if err != nil {
			c.t.Fatalf("decode debug capture %q: %v", c.kind.Kind, err)
		}
		records = append(records, record)
	}
}
