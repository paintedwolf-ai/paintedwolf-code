package guidance_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommandHelpAndCopyConsistency(t *testing.T) {
	t.Parallel()
	packRoot := filepath.Join("..", "..", "config", "packs", "painted-wolf", "platform")

	t.Run("archive notes match recursive mutation limits", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join(packRoot, "tools", "command-language-v1", "archive.json"))
		if err != nil {
			t.Fatalf("read archive.json: %v", err)
		}
		text := string(raw)
		if strings.Contains(text, "10k/100MiB") {
			t.Fatalf("archive.json still lists stale recursive mutation limits 10k/100MiB")
		}
		if !strings.Contains(text, "50000") || !strings.Contains(text, "256") {
			t.Fatalf("archive.json does not state 50000 files and 256 MiB recursive mutation limits")
		}
	})

	t.Run("chown notes do not claim numeric only", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join(packRoot, "tools", "command-language-v1", "mutation.json"))
		if err != nil {
			t.Fatalf("read mutation.json: %v", err)
		}
		if strings.Contains(string(raw), "Numeric UID[:GID] only") {
			t.Fatalf("mutation.json still claims chown accepts numeric UID[:GID] only")
		}
	})

	t.Run("source binary denied notice covers binary writes without blaming viewer", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join(packRoot, "host", "user-notices", "source_binary_denied.yaml"))
		if err != nil {
			t.Fatalf("read source_binary_denied.yaml: %v", err)
		}
		lower := strings.ToLower(string(raw))
		if strings.Contains(lower, "viewer can't") || strings.Contains(lower, "can't show") {
			t.Fatalf("source_binary_denied.yaml still blames the viewer:\n%s", string(raw))
		}
	})

	t.Run("worker type unavailable does not suggest instructing waiting worker", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join(packRoot, "policy", "WORKER_TYPE_UNAVAILABLE.yaml"))
		if err != nil {
			t.Fatalf("read WORKER_TYPE_UNAVAILABLE.yaml: %v", err)
		}
		if strings.Contains(strings.ToLower(string(raw)), "instruct a waiting worker") {
			t.Fatalf("WORKER_TYPE_UNAVAILABLE.yaml still offers instructing a waiting worker:\n%s", string(raw))
		}
	})

	t.Run("har timing example excludes 304 from redirects", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join(packRoot, "host", "python-examples.yaml"))
		if err != nil {
			t.Fatalf("read python-examples.yaml: %v", err)
		}
		if strings.Contains(string(raw), "if 300 <= e['response']['status'] < 400:") {
			t.Fatalf("python-examples.yaml HAR example still classifies 304 as a redirect")
		}
	})
}
