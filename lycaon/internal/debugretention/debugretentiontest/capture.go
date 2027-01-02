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
	"github.com/lycaon/lycaon/internal/debugretention"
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
	parts, err := debugretention.Parts(c.path)
	if err != nil {
		c.t.Fatalf("list debug capture parts %q: %v", c.kind.Kind, err)
	}
	if len(parts) == 0 {
		parts = []string{c.path}
	}
	var records []T
	for _, p := range parts {
		file, err := os.Open(p)
		if err != nil {
			c.t.Fatalf("open debug capture %q (%s): %v", c.kind.Kind, p, err)
		}
		dec := json.NewDecoder(file)
		for {
			var record T
			if err := dec.Decode(&record); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				_ = file.Close()
				c.t.Fatalf("decode debug capture %q (%s): %v", c.kind.Kind, p, err)
			}
			records = append(records, record)
		}
		_ = file.Close()
	}
	return records
}
