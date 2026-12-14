package toolexecution

import (
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func TestPageApprovalUsesMountedDirectory(t *testing.T) {
	for _, tool := range []string{"page_open", "capture_page", "measure_page"} {
		for _, tc := range []struct {
			entry string
			want  []string
		}{
			{"", []string{"site", "site/index.html"}},
			{"index.html", []string{"site", "site/index.html"}},
			{"/index.html", []string{"site", "site/index.html"}},
			{"/nested/", []string{"site", "site/nested", "site/nested/index.html"}},
		} {
			entry := tc.entry
			got := filesFromArgs(tool, map[string]any{"project_dir": "site", "path": entry})
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("%s entry %q: files = %v, want %v", tool, entry, got, tc.want)
			}
		}
	}
}

func TestPageApprovalDoesNotTreatURLPathsAsFiles(t *testing.T) {
	for _, tool := range []string{"page_open", "capture_page", "measure_page"} {
		for _, args := range []map[string]any{
			{"url": "http://localhost:3000/index.html"},
			{"path": "/index.html"},
			{"project_dir": "  ", "path": "/index.html"},
			{"page_handle": "page#1"},
		} {
			if got := filesFromArgs(tool, args); len(got) != 0 {
				t.Errorf("%s args %v: URL path became file target %v", tool, args, got)
			}
		}
	}
	if got := filesFromArgs("read", map[string]any{"path": "/index.html"}); !reflect.DeepEqual(got, []string{"/index.html"}) {
		t.Errorf("ordinary file path changed: %v", got)
	}
}

func TestPageApprovalResolvesWorkspaceDirectory(t *testing.T) {
	root, branch, outside := t.TempDir(), t.TempDir(), t.TempDir()
	tc := tools.ToolContext{Source: tools.InvocationSource{
		Roots: []projectroot.RootRef{{ID: "root", Label: "folder", Path: root, IsPrimary: true}}, ActiveRootID: "root",
	}}
	for _, worker := range []bool{false, true} {
		expected := root
		if worker {
			tc.Source.WorkerBranchRoot = branch
			expected = branch
		}
		for _, tool := range []string{"page_open", "capture_page", "measure_page"} {
			for _, tt := range []struct{ dir, want string }{
				{".", fspath.CanonicalPath(expected)},
				{"site", fspath.CanonicalPath(filepath.Join(expected, "site"))},
				{"@folder/site", fspath.CanonicalPath(filepath.Join(expected, "site"))},
				{outside, fspath.CanonicalPath(outside)},
				{"@missing/site", ""},
			} {
				got := ResolvedApprovalFiles(tool, map[string]any{"project_dir": tt.dir, "path": "/index.html"}, tc)
				want := []string{tt.want, ""}
				if tt.want != "" {
					want[1] = fspath.CanonicalPath(filepath.Join(tt.want, "index.html"))
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("worker=%t tool=%s dir=%q: got %v want %q", worker, tool, tt.dir, got, tt.want)
				}
			}
		}
	}
}

func TestPageApprovalRetainsEntryDenials(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		entries []string
	}{
		{"private.html", []string{"private.html", "/private.html"}},
		{"index.html", []string{"", "/nested/"}},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			configtest.Overlay(t, map[config.Rel]string{config.SecurityApprovals: "rules:\n  - category: path\n    pattern: " + tc.pattern + "\n    effect: deny\n"})
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
			testutil.FailErr(t, "load approval store", err)
			gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			for _, tool := range []string{"page_open", "capture_page", "measure_page"} {
				for _, entry := range tc.entries {
					action := proposedActionFromPolicy(platform.PolicyContext{ToolName: tool, ToolArgs: map[string]any{"project_dir": ".", "path": entry}})
					result, err := gate.Evaluate(t.Context(), action)
					testutil.FailErr(t, "evaluate static entry policy", err)
					if !result.Denied || result.DenyCode != policycode.ApprovalRuleDenied {
						t.Fatalf("%s entry %q bypassed path deny: %+v", tool, entry, result)
					}
				}
			}
		})
	}
}

// Approval path review reads each bundled tool's declared path arguments, and
// treats every string of a tool without a bundled schema as a file.
func TestApprovalFilesFollowSchemaPathArguments(t *testing.T) {
	schemas, err := toolschema.LoadBundled()
	if err != nil {
		t.Fatalf("LoadBundled: %v", err)
	}
	for name, entry := range schemas.Tools {
		if toolPathEntry(name) == nil {
			t.Errorf("%s: bundled schema not found for approval review", name)
			continue
		}
		args := map[string]any{"undefined_argument": "undefined"}
		got := toolschema.PathArgumentValues(&entry, args)
		if !slices.Equal(got, []string{"undefined"}) {
			t.Errorf("%s: undefined argument = %q", name, got)
		}
	}
	got := filesFromArgs("tool_without_a_bundled_schema", map[string]any{"query": "text", "nested": []any{"value"}})
	slices.Sort(got)
	if !slices.Equal(got, []string{"text", "value"}) {
		t.Errorf("unknown tool files = %q", got)
	}
}
func TestCaptureApprovalWritesOnlyTheDownloadDirectory(t *testing.T) {
	read := nativePathTargetsFromArgs("capture_page", map[string]any{"project_dir": "site", "path": "index.html"})
	want := []hitl.NativePathTarget{{Path: "site"}, {Path: "site/index.html"}}
	if !reflect.DeepEqual(read, want) {
		t.Fatalf("capture without download_dir targets = %+v, want %+v", read, want)
	}
	url := nativePathTargetsFromArgs("capture_page", map[string]any{"url": "http://localhost:3000/"})
	if url == nil || len(url) != 0 {
		t.Fatalf("url capture targets = %#v, want declared and empty", url)
	}
	write := nativePathTargetsFromArgs("capture_page", map[string]any{"project_dir": "site", "download_dir": " downloads "})
	want = append(want, hitl.NativePathTarget{Path: "downloads", Write: true})
	if !reflect.DeepEqual(write, want) {
		t.Fatalf("capture with download_dir targets = %+v, want %+v", write, want)
	}
	if got := filesFromArgs("capture_page", map[string]any{"project_dir": "site", "download_dir": "downloads"}); !reflect.DeepEqual(got, []string{"site", "site/index.html", "downloads"}) {
		t.Fatalf("capture files = %v", got)
	}
}
