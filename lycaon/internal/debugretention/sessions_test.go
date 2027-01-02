package debugretention

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/debugpaths"
	"github.com/lycaon/lycaon/internal/testutil"
)

type seededSession struct {
	name  string
	bytes int
	age   time.Duration
}

func seedSessions(t *testing.T, root string, entries []seededSession) string {
	t.Helper()
	sessions := filepath.Join(debugpaths.DebugRootUnder(root), "sessions")
	now := time.Now()
	for _, entry := range entries {
		path := filepath.Join(sessions, entry.name, "llm-requests.jsonl")
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(path), 0o700))
		testutil.FailErr(t, "write", os.WriteFile(path, bytes.Repeat([]byte("a"), entry.bytes), 0o600))
		stamp := now.Add(-entry.age)
		testutil.FailErr(t, "age file", os.Chtimes(path, stamp, stamp))
	}
	return sessions
}

func assertSessionsState(t *testing.T, sessions string, removed, kept []string) {
	t.Helper()
	for _, name := range removed {
		if _, err := os.Stat(filepath.Join(sessions, name)); !os.IsNotExist(err) {
			t.Fatalf("session %s survived: %v", name, err)
		}
	}
	for _, name := range kept {
		if _, err := os.Stat(filepath.Join(sessions, name)); err != nil {
			t.Fatalf("session %s removed: %v", name, err)
		}
	}
}

func TestPruneSessionsHonorsCountBytesAndActiveCapture(t *testing.T) {
	t.Run("count_limit_only", func(t *testing.T) {
		root := t.TempDir()
		sessions := seedSessions(t, root, []seededSession{
			{name: "old", bytes: 8, age: 3 * time.Hour},
			{name: "middle", bytes: 8, age: 2 * time.Hour},
			{name: "newest", bytes: 8, age: 1 * time.Hour},
		})
		err := PruneSessions(t.Context(), root, Config{
			MaxSessions: 2, MaxTotalBytes: 1024, SweepInterval: time.Hour,
		})
		testutil.FailErr(t, "prune by count", err)
		assertSessionsState(t, sessions, []string{"old"}, []string{"middle", "newest"})
	})

	t.Run("bytes_limit_only", func(t *testing.T) {
		root := t.TempDir()
		sessions := seedSessions(t, root, []seededSession{
			{name: "old", bytes: 10, age: 3 * time.Hour},
			{name: "middle", bytes: 10, age: 2 * time.Hour},
			{name: "newest", bytes: 10, age: 1 * time.Hour},
		})
		err := PruneSessions(t.Context(), root, Config{
			MaxSessions: 10, MaxTotalBytes: 20, SweepInterval: time.Hour,
		})
		testutil.FailErr(t, "prune by bytes", err)
		assertSessionsState(t, sessions, []string{"old"}, []string{"middle", "newest"})
	})

	t.Run("protects_oldest_active_session", func(t *testing.T) {
		root := t.TempDir()
		sessions := seedSessions(t, root, []seededSession{
			{name: "active-old", bytes: 8, age: 3 * time.Hour},
			{name: "middle", bytes: 8, age: 2 * time.Hour},
			{name: "newest", bytes: 8, age: 1 * time.Hour},
		})
		t.Setenv("LYCAON_LLM_DEBUG_FILE", filepath.Join(sessions, "active-old", "llm-requests.jsonl"))
		err := PruneSessions(t.Context(), root, Config{
			MaxSessions: 2, MaxTotalBytes: 1024, SweepInterval: time.Hour,
		})
		testutil.FailErr(t, "prune with protected oldest session", err)
		assertSessionsState(t, sessions, []string{"middle"}, []string{"active-old", "newest"})
	})

	t.Run("protects_oldest_latest_symlink", func(t *testing.T) {
		root := t.TempDir()
		sessions := seedSessions(t, root, []seededSession{
			{name: "latest-old", bytes: 8, age: 3 * time.Hour},
			{name: "middle", bytes: 8, age: 2 * time.Hour},
			{name: "newest", bytes: 8, age: 1 * time.Hour},
		})
		latestLink := filepath.Join(debugpaths.DebugRootUnder(root), "latest")
		testutil.FailErr(t, "symlink latest", os.Symlink(filepath.Join(sessions, "latest-old"), latestLink))
		err := PruneSessions(t.Context(), root, Config{
			MaxSessions: 2, MaxTotalBytes: 1024, SweepInterval: time.Hour,
		})
		testutil.FailErr(t, "prune with latest symlink on oldest session", err)
		assertSessionsState(t, sessions, []string{"middle"}, []string{"latest-old", "newest"})
	})
	t.Run("prunes_oldest_parts_of_protected_session_never_newest", func(t *testing.T) {
		root := t.TempDir()
		sessions := filepath.Join(debugpaths.DebugRootUnder(root), "sessions")
		activeDir := filepath.Join(sessions, "active")
		testutil.FailErr(t, "mkdir", os.MkdirAll(activeDir, 0o700))

		base := filepath.Join(activeDir, "llm-requests.jsonl")
		part1 := PartPath(base, 1)
		part2 := PartPath(base, 2)
		part3 := PartPath(base, 3)
		now := time.Now()
		for i, p := range []string{part1, part2, part3} {
			testutil.FailErr(t, "write part", os.WriteFile(p, bytes.Repeat([]byte("x"), 10), 0o600))
			stamp := now.Add(-time.Duration(3-i) * time.Hour)
			testutil.FailErr(t, "age part", os.Chtimes(p, stamp, stamp))
		}
		t.Setenv("LYCAON_LLM_DEBUG_FILE", base)

		// Total is 30 bytes; cap is 15 bytes -> part1 and part2 are removed,
		// leaving only part3 (the running session's newest part).
		err := PruneSessions(t.Context(), root, Config{
			MaxSessions: 10, MaxTotalBytes: 15, SweepInterval: time.Hour,
		})
		testutil.FailErr(t, "prune protected parts", err)
		if _, err := os.Stat(part1); !os.IsNotExist(err) {
			t.Fatalf("part1 survived: %v", err)
		}
		if _, err := os.Stat(part2); !os.IsNotExist(err) {
			t.Fatalf("part2 survived: %v", err)
		}
		if _, err := os.Stat(part3); err != nil {
			t.Fatalf("newest part3 was removed: %v", err)
		}

		// Even when MaxTotalBytes is smaller than the single newest part, the
		// running session's newest part is never removed.
		err = PruneSessions(t.Context(), root, Config{
			MaxSessions: 10, MaxTotalBytes: 5, SweepInterval: time.Hour,
		})
		testutil.FailErr(t, "prune below newest part", err)
		if _, err := os.Stat(part3); err != nil {
			t.Fatalf("newest part3 removed below cap: %v", err)
		}
	})
}

func TestDefaultConfigIsBounded(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.MaxFileBytes <= 0 || cfg.MaxSessions <= 0 || cfg.MaxTotalBytes <= 0 || cfg.SweepInterval <= 0 {
		t.Fatalf("invalid bundled config: %+v", cfg)
	}
}
