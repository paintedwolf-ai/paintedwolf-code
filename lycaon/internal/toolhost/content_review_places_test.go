package toolhost_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// reviewFolders is a project with a primary folder, a second one, and one
// attached inside the primary folder.
type reviewFolders struct {
	primary, second, nested projectroot.RootRef
}

func newReviewFolders(t *testing.T) reviewFolders {
	t.Helper()
	primary := t.TempDir()
	nested := filepath.Join(primary, "vendor", "nested")
	testutil.FailErr(t, "create nested folder", os.MkdirAll(nested, 0o755))
	return reviewFolders{
		primary: projectroot.RootRef{ID: "primary", Label: "main", Path: primary, IsPrimary: true},
		second:  projectroot.RootRef{ID: "second", Label: "tools", Path: t.TempDir()},
		nested:  projectroot.RootRef{ID: "nested", Label: "nested", Path: nested},
	}
}

func (f reviewFolders) all() []projectroot.RootRef {
	return []projectroot.RootRef{f.primary, f.second, f.nested}
}

func (f reviewFolders) service(t *testing.T, device ...settings.ContentReviewRule) *toolhost.ContentApplyService {
	t.Helper()
	review, err := settings.NewReviewStoreAt(filepath.Join(t.TempDir(), "review.yaml"))
	testutil.FailErr(t, "create review rules", err)
	testutil.FailErr(t, "store device rules", review.PutGlobal(settings.ReviewConfig{ReviewPaths: device}))
	return &toolhost.ContentApplyService{Mgr: undecided{}, Review: review}
}

func writeReviewFile(t *testing.T, folder projectroot.RootRef, body string) {
	t.Helper()
	overlay := filepath.Join(folder.Path, settingsoverlay.DirName())
	testutil.FailErr(t, "create overlay", os.MkdirAll(overlay, 0o755))
	testutil.FailErr(t, "write review rules", os.WriteFile(filepath.Join(overlay, settingsoverlay.BasenameReview), []byte(body), 0o600))
}

// Which rules hold for a file follows from the folders that hold rule and file,
// never from the folder a chat has open or from a worker's copy.
func TestReviewRulesHoldByFolder(t *testing.T) {
	const pattern = "secrets/**"
	for holder, holds := range map[string]map[string]bool{
		"device":  {"primary": true, "second": true, "nested": true},
		"primary": {"primary": true, "second": true, "nested": true},
		"second":  {"second": true},
		"nested":  {"nested": true},
	} {
		folders := newReviewFolders(t)
		var device []settings.ContentReviewRule
		if holder == "device" {
			device = append(device, settings.ContentReviewRule{Path: pattern})
		}
		for _, folder := range folders.all() {
			if folder.ID == holder {
				writeReviewFile(t, folder, "review_paths:\n  - path: "+pattern+"\n")
			}
		}
		service := folders.service(t, device...)
		for _, file := range folders.all() {
			for _, open := range folders.all() {
				for _, branch := range []string{"", t.TempDir()} {
					tctx := tools.ToolContext{Source: tools.InvocationSource{Roots: folders.all(), ActiveRootID: open.ID, WorkerBranchRoot: branch}}
					dir, err := tools.CallerRootDir(tctx, file)
					testutil.FailErr(t, "locate the caller's folder", err)
					for name, covered := range map[string]bool{"secrets/key.pem": holds[file.ID], "src/main.go": false} {
						need, err := service.RequiresReview(t.Context(), "write", projectpaths.Resolved{Abs: filepath.Join(dir, name)}, tctx)
						testutil.FailErr(t, "decide review", err)
						if need.Required != covered {
							t.Errorf("%s rule, %s in %s, open %s, worker %v: asks = %v, want %v", holder, name, file.ID, open.ID, branch != "", need.Required, covered)
						}
					}
				}
			}
		}
	}
}

// Rules that cannot be read refuse a change of each file they may cover and of
// no other, whichever way the change is made. Nobody is asked: an answer would
// not repair the file.
func TestUnreadReviewRulesRefuseChangesInTheirFolder(t *testing.T) {
	for holder, holds := range map[string]map[string]bool{
		"primary": {"primary": true, "second": true, "nested": true},
		"second":  {"second": true},
	} {
		folders := newReviewFolders(t)
		for _, folder := range folders.all() {
			if folder.ID == holder {
				writeReviewFile(t, folder, "review_paths: [")
			}
		}
		service := folders.service(t)
		tctx := tools.ToolContext{Source: tools.InvocationSource{Roots: folders.all(), ActiveRootID: "second"}}
		for _, file := range folders.all() {
			change := tools.FileChange{Path: filepath.Join(file.Path, "a.txt"), Preview: api.ApprovalFileChange{Operation: string(api.SourceChangeOpDelete)}}
			reviews, prepared := service.ReviewsFileChanges(t.Context(), "delete", []tools.FileChange{change}, tctx)
			need, authored := service.RequiresReview(t.Context(), "write", projectpaths.Resolved{Abs: change.Path}, tctx)
			for _, err := range []error{prepared, authored} {
				reject := toolrejection.AsToolReject(err)
				if refused := reject != nil && reject.Code == policycode.ReviewSettingsUnreadable; refused != holds[file.ID] || !refused && err != nil {
					t.Errorf("%s folder's rules unread, file in %s: %v, want refused %v", holder, file.ID, err, holds[file.ID])
				}
			}
			if len(reviews) > 0 || need.Required {
				t.Errorf("%s folder's rules unread, file in %s: a person was asked", holder, file.ID)
			}
		}
	}
}

// A folder that is removed or moved asks for the reviewed files it takes along
// and for the reviewed places it puts files into.
func TestFolderChangesAskForTheFilesInside(t *testing.T) {
	folders := newReviewFolders(t)
	root := folders.primary.Path
	for _, file := range []string{"app/secrets/key.pem", "app/main.go", "plain/main.go", "secrets/other.pem"} {
		path := filepath.Join(root, file)
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o755))
		testutil.FailErr(t, "write file", os.WriteFile(path, []byte(file), 0o644))
	}
	tctx := tools.ToolContext{Source: tools.InvocationSource{Roots: folders.all(), ActiveRootID: "primary"}}
	remove, move, create := api.SourceChangeOpDelete, api.SourceChangeOpRename, api.SourceChangeOpCreate
	for _, tc := range []struct {
		op       api.SourceChangeOp
		from, to string
		pattern  string
		asks     []string
	}{
		{op: remove, to: "app", pattern: "app/secrets/**", asks: []string{"app/secrets/key.pem"}},
		{op: remove, to: "app", pattern: "*.pem", asks: []string{"app/secrets/key.pem"}},
		{op: remove, to: "secrets", pattern: "secrets/**", asks: []string{"secrets/other.pem"}},
		{op: remove, to: "plain", pattern: "*.pem"},
		{op: move, from: "app", to: "moved", pattern: "app/secrets/**", asks: []string{"app/secrets/key.pem"}},
		{op: move, from: "plain", to: "moved", pattern: "moved/*.go", asks: []string{"moved/main.go"}},
		{op: move, from: "app", to: "moved", pattern: "*.pem", asks: []string{"moved/secrets/key.pem", "app/secrets/key.pem"}},
		{op: move, from: "plain", to: "moved", pattern: "secrets/**"},
		{op: create, to: "secrets/new", pattern: "secrets/**"},
	} {
		change := tools.FileChange{Path: filepath.Join(root, tc.to), Folder: true, Preview: api.ApprovalFileChange{Operation: string(tc.op)}}
		if tc.from != "" {
			change.FromPath = filepath.Join(root, tc.from)
		}
		var asked []string
		if change.ChangesFiles() {
			reviews, err := folders.service(t, settings.ContentReviewRule{Path: tc.pattern}).ReviewsFileChanges(t.Context(), string(tc.op), []tools.FileChange{change}, tctx)
			testutil.FailErr(t, "decide reviews", err)
			for _, review := range reviews {
				asked = append(asked, review.Path)
			}
		}
		if len(asked) != len(tc.asks) {
			t.Errorf("%s %s %s under %s asks for %v, want %v", tc.op, tc.from, tc.to, tc.pattern, asked, tc.asks)
			continue
		}
		for i := range asked {
			if asked[i] != tc.asks[i] {
				t.Errorf("%s %s %s under %s asks for %v, want %v", tc.op, tc.from, tc.to, tc.pattern, asked, tc.asks)
			}
		}
	}
}
