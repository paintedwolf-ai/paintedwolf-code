package briefingstore

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/briefing"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestBriefingTargetKindsMatchMigratedSchema(t *testing.T) {
	f := newFixture(t)
	epoch := f.epoch(t)
	var schema string
	err := f.database.QueryRowContext(t.Context(), `SELECT sql FROM sqlite_schema WHERE name='briefing_targets' AND type='table'`).Scan(&schema)
	testutil.FailErr(t, "read briefing target schema", err)
	schema = regexp.MustCompile(`--[^\n]*`).ReplaceAllString(schema, "")
	check := regexp.MustCompile(`(?i)CHECK\s*\(\s*target_kind\s+IN\s*\(([^)]*)\)\s*\)`).FindStringSubmatch(schema)
	if len(check) != 2 {
		t.Fatal("briefing_targets has no target_kind allowlist")
	}
	allowed := strings.Split(check[1], ",")
	for i := range allowed {
		allowed[i] = strings.Trim(strings.TrimSpace(allowed[i]), "'")
	}

	kinds := []briefing.TargetKind{
		briefing.TargetEffect, briefing.TargetCommand, briefing.TargetGit,
		briefing.TargetOutside, briefing.TargetActivity, briefing.TargetWorker,
	}
	declared := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		declared = append(declared, string(kind))
		req, _ := request("schema-"+string(kind), "purpose", "fixture")
		req.TargetKind = kind
		_, err := f.store.StartAttempt(t.Context(), req, epoch, nil)
		testutil.FailErr(t, "insert declared kind "+string(kind), err)
	}
	slices.Sort(allowed)
	slices.Sort(declared)
	if !slices.Equal(declared, allowed) {
		t.Fatalf("Go target kinds %v, schema permits %v", declared, allowed)
	}
}
