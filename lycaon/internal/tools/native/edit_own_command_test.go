package native

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/toolrejection"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestACOC02EditMissOnOwnCommandEffectsIsAnOrdinaryMiss(t *testing.T) {
	own := sourceledger.Effect{Origin: api.SourceChangeOriginExternal, SessionID: "test-session", CommandWindowID: "window-1", Op: api.SourceChangeOpWrite, Ordinal: 9, TS: time.Date(2026, 8, 26, 14, 5, 0, 0, time.UTC)}
	person := sourceledger.Effect{Origin: api.SourceChangeOriginUser, Op: api.SourceChangeOpWrite, Ordinal: 8, TS: time.Date(2026, 8, 26, 14, 2, 0, 0, time.UTC)}
	otherWindow := sourceledger.Effect{Origin: api.SourceChangeOriginExternal, SessionID: "other-session", CommandWindowID: "window-2", Op: api.SourceChangeOpWrite, Ordinal: 7, TS: time.Date(2026, 8, 26, 14, 1, 0, 0, time.UTC)}
	for _, tc := range []struct {
		name      string
		effects   []sourceledger.Effect
		wantCode  string
		wantCount int
		wantActor string
		wantAt    string
	}{
		{"only the session's own command", []sourceledger.Effect{own}, "EDIT_OLD_STRING_NOT_FOUND", 0, "", ""},
		{"own command and a person", []sourceledger.Effect{own, person}, "EDIT_TARGET_CHANGED_BY_OTHERS", 1, string(sourceledger.ActorUser), "2026-08-26 14:02 UTC"},
		{"another session's command", []sourceledger.Effect{otherWindow}, "EDIT_TARGET_CHANGED_BY_OTHERS", 1, string(sourceledger.ActorExternal), "2026-08-26 14:01 UTC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			_, sha := nativefixture.WriteFile(t, dir, "main.go", "package main\n")
			ledger := &nativefixture.SourceLedger{
				Floor: 1, FloorFound: true,
				Heads:   map[string]sourceledger.BranchHead{"r1/main.go": {FileID: "f1", VersionID: "v2", SHA256: sha, State: "content"}},
				Effects: map[string][]sourceledger.Effect{"f1": tc.effects},
			}
			err := EditMiss(context.Background(), nativefixture.LedgerContext(dir, ledger), "main.go", filepath.Join(dir, "main.go"), "package main\n", "package moved", "package main")
			var reject *toolrejection.ToolReject
			if !errors.As(err, &reject) || reject.Code.String() != tc.wantCode {
				t.Fatalf("edit miss = %v, want %s", err, tc.wantCode)
			}
			if tc.wantCount == 0 {
				if _, ok := reject.Data["changed_by"]; ok {
					t.Fatalf("own-only miss leaked changed_by: %+v", reject.Data)
				}
				if _, ok := reject.Data["change_count"]; ok {
					t.Fatalf("own-only miss leaked change_count: %+v", reject.Data)
				}
				return
			}
			if reject.Data["change_count"] != tc.wantCount {
				t.Fatalf("change_count = %v, want %d", reject.Data["change_count"], tc.wantCount)
			}
			rows, ok := reject.Data["changed_by"].([]map[string]any)
			if !ok || len(rows) != 1 || rows[0]["actor"] != tc.wantActor || rows[0]["op"] != string(api.SourceChangeOpWrite) || rows[0]["at"] != tc.wantAt {
				t.Fatalf("changed_by = %#v, want actor=%q op=%q at=%q", reject.Data["changed_by"], tc.wantActor, api.SourceChangeOpWrite, tc.wantAt)
			}
		})
	}
}
