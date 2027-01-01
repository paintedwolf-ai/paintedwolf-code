package cadence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectignore"
	scanbase "github.com/lycaon/lycaon/internal/scan"

	"gopkg.in/yaml.v3"

	scanignore "github.com/lycaon/lycaon/internal/scan/ignores"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func ledgerCadence(store *scanbase.SQLStore) *IgnoreService {
	return &IgnoreService{
		Store: store.Ignores,
		OverlayRootsApply: func(_ context.Context, rootPaths []string) []string {
			return rootPaths
		},
	}
}

func TestLedgerIgnoreDisplacesOpenAndIsWithdrawable(t *testing.T) {
	root := ledgerRoot(t)
	store := ledgerFixture(t, root, "sast", "execution-1")
	cadence := ledgerCadence(store)

	finding := findingstest.Finding("rule-a", api.FindingLevelHigh, "a", "a.go", 1)
	scan := ledgerScan(t, store, "scan-1", root, "sast", api.ScanTargetPaths, api.ScanCoverageComplete, finding)
	scan.ExecutionFingerprint = "execution-1"
	at := time.Date(2026, 9, 10, 10, 0, 0, 0, time.UTC)
	testutil.FailErr(t, "introduce", store.Findings.RecordFindingHistory(t.Context(), &scan, scanbase.FindingHistory{Introduced: []api.SecurityFinding{finding}}, at))

	catalog, err := cadence.AddIgnore(t.Context(), root, api.FindingIgnoreEntry{
		Path: "a.go", Reason: "fixture material",
	})
	testutil.FailErr(t, "add ignore", err)
	entryID := ""
	for _, rule := range catalog.Rules {
		if rule.Source == "project" {
			entryID = rule.ID
		}
	}
	if entryID == "" {
		t.Fatalf("the project entry was not written back: %+v", catalog.Rules)
	}

	page, err := cadence.FindingLedger(t.Context(), root, api.FindingLedgerQueryRequest{Limit: 100})
	testutil.FailErr(t, "read ledger", err)
	if len(page.Entries) != 1 || page.Entries[0].State != api.FindingLedgerIgnored {
		t.Fatalf("state under a live ignore = %+v, want ignored", page.Entries)
	}
	if page.Counts.Open != 0 || page.Counts.Ignored != 1 {
		t.Fatalf("counts = %+v, want the row counted once, as ignored", page.Counts)
	}
	if ignore := page.Entries[0].Ignore; ignore == nil || ignore.Reason != "fixture material" {
		t.Fatalf("ignore on the row = %+v, want the decision that covered it", page.Entries[0].Ignore)
	}

	if _, err := cadence.RemoveIgnore(t.Context(), root, entryID); err != nil {
		testutil.FailErr(t, "remove ignore", err)
	}
	page, err = cadence.FindingLedger(t.Context(), root, api.FindingLedgerQueryRequest{Limit: 100})
	testutil.FailErr(t, "read ledger", err)
	if page.Entries[0].State != api.FindingLedgerOpen || page.Entries[0].Ignore != nil {
		t.Fatalf("state after withdrawal = %+v, want open with no decision", page.Entries[0])
	}
}

func TestLedgerIgnoreExpiryReturnsTheFindingToOpen(t *testing.T) {
	root := ledgerRoot(t)
	store := ledgerFixture(t, root, "sast", "execution-1")
	cadence := ledgerCadence(store)

	finding := findingstest.Finding("rule-a", api.FindingLevelHigh, "a", "a.go", 1)
	scan := ledgerScan(t, store, "scan-1", root, "sast", api.ScanTargetPaths, api.ScanCoverageComplete, finding)
	scan.ExecutionFingerprint = "execution-1"
	testutil.FailErr(t, "introduce", store.Findings.RecordFindingHistory(t.Context(), &scan, scanbase.FindingHistory{Introduced: []api.SecurityFinding{finding}}, time.Now().UTC()))

	yesterday := time.Now().UTC().AddDate(0, 0, -1).Format(time.DateOnly)
	if _, err := cadence.AddIgnore(t.Context(), root, api.FindingIgnoreEntry{
		Path: "a.go", Reason: "was meant to be temporary", ExpiresOn: yesterday,
	}); err != nil {
		testutil.FailErr(t, "add ignore", err)
	}

	page, err := cadence.FindingLedger(t.Context(), root, api.FindingLedgerQueryRequest{Limit: 100})
	testutil.FailErr(t, "read ledger", err)
	entry := page.Entries[0]
	if entry.State != api.FindingLedgerOpen {
		t.Fatalf("state under a lapsed ignore = %q, want open", entry.State)
	}
	if entry.Ignore == nil || !entry.Ignore.Expired {
		t.Fatalf("ignore on the row = %+v, want the lapsed decision", entry.Ignore)
	}
}

func TestLedgerAppliesAnIgnoreFileEditedOutsideTheHost(t *testing.T) {
	root := ledgerRoot(t)
	store := ledgerFixture(t, root, "sast", "execution-1")
	cadence := ledgerCadence(store)

	finding := findingstest.Finding("rule-a", api.FindingLevelHigh, "a", "a.go", 1)
	scan := ledgerScan(t, store, "scan-1", root, "sast", api.ScanTargetPaths, api.ScanCoverageComplete, finding)
	scan.ExecutionFingerprint = "execution-1"
	testutil.FailErr(t, "introduce", store.Findings.RecordFindingHistory(t.Context(), &scan, scanbase.FindingHistory{Introduced: []api.SecurityFinding{finding}}, time.Now().UTC()))
	if _, err := cadence.FindingLedger(t.Context(), root, api.FindingLedgerQueryRequest{Limit: 1}); err != nil {
		testutil.FailErr(t, "prime ledger", err)
	}

	path := projectignore.Path(root)
	testutil.FailErr(t, "mark ignore overlay format", settingsoverlay.EnsureCurrentFormat(root))
	testutil.FailErr(t, "overlay dir", os.MkdirAll(filepath.Dir(path), 0o755))
	testutil.FailErr(t, "write ignore file", os.WriteFile(path, []byte(
		"version: 1\nfindings:\n  - kind: sast\n    reason: handed to us by a teammate\n"), 0o644))

	page, err := cadence.FindingLedger(t.Context(), root, api.FindingLedgerQueryRequest{Limit: 100})
	testutil.FailErr(t, "read ledger", err)
	if page.Entries[0].State != api.FindingLedgerIgnored {
		t.Fatalf("state after a hand edit = %q, want ignored", page.Entries[0].State)
	}
}

// beforeTxDatabase runs a step of another writer just before a transaction opens.
type beforeTxDatabase struct {
	db.Handle
	before func()
}

func (d *beforeTxDatabase) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if step := d.before; step != nil {
		d.before = nil
		step()
	}
	return d.Handle.BeginTx(ctx, opts)
}

func TestIgnoreAppliesToAFindingRecordedDuringTheSync(t *testing.T) {
	root := ledgerRoot(t)
	store := ledgerFixture(t, root, "sast", "execution-1")
	early := findingstest.Finding("rule-early", api.FindingLevelHigh, "early", "a.go", 1)
	late := findingstest.Finding("rule-late", api.FindingLevelHigh, "late", "a.go", 2)
	scan := ledgerScan(t, store, "scan-1", root, "sast", api.ScanTargetPaths, api.ScanCoverageComplete, early, late)
	scan.ExecutionFingerprint = "execution-1"
	record := func(finding api.SecurityFinding) {
		testutil.FailErr(t, "record "+finding.RuleID, store.Findings.RecordFindingHistory(t.Context(), &scan, scanbase.FindingHistory{Introduced: []api.SecurityFinding{finding}}, time.Now().UTC()))
	}
	record(early)
	path := projectignore.Path(root)
	testutil.FailErr(t, "mark ignore overlay format", settingsoverlay.EnsureCurrentFormat(root))
	testutil.FailErr(t, "overlay dir", os.MkdirAll(filepath.Dir(path), 0o755))
	testutil.FailErr(t, "write ignore file", os.WriteFile(path, []byte(
		"version: 1\nfindings:\n  - kind: sast\n    reason: accepted\n"), 0o644))

	ignores := scanbase.NewSQLStore(&beforeTxDatabase{Handle: store.DB(), before: func() { record(late) }}).Ignores
	for range 2 {
		_, err := ignores.SyncIgnores(t.Context(), root, []string{root})
		testutil.FailErr(t, "sync ignores", err)
	}
	states := ledgerStates(t, store, root)
	if states["rule-early"] != api.FindingLedgerIgnored || states["rule-late"] != api.FindingLedgerIgnored {
		t.Fatalf("states = %v, want both findings ignored", states)
	}
}

func TestLedgerRefusesAnIgnoreForAnUntrustedProject(t *testing.T) {
	root := ledgerRoot(t)
	store := ledgerFixture(t, root, "sast", "execution-1")
	closed := &IgnoreService{Store: store.Ignores}

	finding := findingstest.Finding("rule-a", api.FindingLevelHigh, "a", "a.go", 1)
	scan := ledgerScan(t, store, "scan-1", root, "sast", api.ScanTargetPaths, api.ScanCoverageComplete, finding)
	scan.ExecutionFingerprint = "execution-1"
	testutil.FailErr(t, "introduce", store.Findings.RecordFindingHistory(t.Context(), &scan, scanbase.FindingHistory{Introduced: []api.SecurityFinding{finding}}, time.Now().UTC()))

	if _, err := closed.AddIgnore(t.Context(), root, api.FindingIgnoreEntry{
		Path: "a.go", Reason: "not going to happen",
	}); !errors.Is(err, scanignore.ErrIgnoreProjectNotTrusted) {
		t.Fatalf("err = %v, want ErrIgnoreProjectNotTrusted", err)
	}

	path := projectignore.Path(root)
	testutil.FailErr(t, "mark ignore overlay format", settingsoverlay.EnsureCurrentFormat(root))
	testutil.FailErr(t, "overlay dir", os.MkdirAll(filepath.Dir(path), 0o755))
	testutil.FailErr(t, "write ignore file", os.WriteFile(path,
		[]byte("version: 1\nfindings:\n  - path: a.go\n    reason: snuck in\n"), 0o644))
	page, err := closed.FindingLedger(t.Context(), root, api.FindingLedgerQueryRequest{Limit: 10})
	testutil.FailErr(t, "read ledger", err)
	if page.Entries[0].State != api.FindingLedgerOpen {
		t.Fatalf("state = %q, want an untrusted project's ignore file to be inert", page.Entries[0].State)
	}
}

func TestLedgerRejectsAnIgnoreEntryNamingNothing(t *testing.T) {
	root := ledgerRoot(t)
	cadence := ledgerCadence(ledgerFixture(t, root, "sast", "execution-1"))
	if _, err := cadence.AddIgnore(t.Context(), root, api.FindingIgnoreEntry{Reason: "everything"}); !errors.Is(err, scanignore.ErrIgnoreNoPredicate) {
		t.Fatalf("an entry with no predicate was accepted: %v", err)
	}
	if _, err := cadence.AddIgnore(t.Context(), root, api.FindingIgnoreEntry{Path: "a.go"}); !errors.Is(err, scanignore.ErrIgnoreNoReason) {
		t.Fatalf("an entry with no reason was accepted: %v", err)
	}
}

func TestIgnoreServiceSharedPreviewConversionRoundTrip(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "schemas", "fixtures", "ignore-scope-cases.json"))
	testutil.FailErr(t, "read shared fixture", err)
	var fixture struct {
		PreviewCases []struct {
			Name               string                 `json:"name"`
			Entry              api.FindingIgnoreEntry `json:"entry"`
			ExpectedYamlFields map[string]string      `json:"expectedYamlFields"`
		} `json:"previewCases"`
	}
	testutil.FailErr(t, "parse shared fixture", json.Unmarshal(raw, &fixture))
	if len(fixture.PreviewCases) == 0 {
		t.Fatal("shared fixture previewCases must be non-empty")
	}

	for _, tc := range fixture.PreviewCases {
		t.Run(tc.Name, func(t *testing.T) {
			root := ledgerRoot(t)
			cadence := ledgerCadence(ledgerFixture(t, root, "sast", "execution-1"))
			catalog, err := cadence.AddIgnore(t.Context(), root, tc.Entry)
			testutil.FailErr(t, "AddIgnore through service", err)

			body, err := os.ReadFile(projectignore.Path(root))
			testutil.FailErr(t, "read ignores.yaml", err)
			var doc struct {
				Version  int                 `yaml:"version"`
				Findings []map[string]string `yaml:"findings"`
			}
			testutil.FailErr(t, "unmarshal ignores.yaml", yaml.Unmarshal(body, &doc))
			if len(doc.Findings) != 1 {
				t.Fatalf("expected 1 finding in ignores.yaml, got %d", len(doc.Findings))
			}
			gotYaml := doc.Findings[0]
			delete(gotYaml, "id")
			if len(gotYaml) != len(tc.ExpectedYamlFields) {
				t.Fatalf("service YAML fields = %v, want %v", gotYaml, tc.ExpectedYamlFields)
			}
			for k, wantV := range tc.ExpectedYamlFields {
				if gotYaml[k] != wantV {
					t.Fatalf("YAML field %q = %q, want %q", k, gotYaml[k], wantV)
				}
			}

			var projectRules []api.FindingIgnoreRule
			for _, rule := range catalog.Rules {
				if rule.Source == "project" {
					projectRules = append(projectRules, rule)
				}
			}
			if len(projectRules) != 1 {
				t.Fatalf("expected 1 project rule returned by service, got %+v", catalog.Rules)
			}
			gotAPI := projectRules[0]
			if gotAPI.Path != tc.Entry.Path ||
				gotAPI.Kind != tc.Entry.Kind ||
				gotAPI.Scanner != tc.Entry.Scanner ||
				gotAPI.Rule != tc.Entry.Rule ||
				gotAPI.Advisory != tc.Entry.Advisory ||
				gotAPI.Fingerprint != tc.Entry.Fingerprint ||
				gotAPI.Reason != tc.Entry.Reason ||
				gotAPI.Justification != tc.Entry.Justification ||
				gotAPI.ExpiresOn != tc.Entry.ExpiresOn {
				t.Fatalf("service round-trip entry = %+v, want %+v", gotAPI, tc.Entry)
			}
		})
	}
}
