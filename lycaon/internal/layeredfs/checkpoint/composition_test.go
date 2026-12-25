package checkpoint

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

const unchangedProject = "as the results found it"

const composedText = "one\ntwo\nthree\nfour\nfive\nsix\nseven\n"

// A composition holds what promoting the same results in the same order leaves
// on disk: the same files, bytes, modes, links and removals, and the same conflicts.
func TestCompositionEqualsPromotingInTheSameOrder(t *testing.T) {
	t.Parallel()
	origin := t.TempDir()
	seedComposedProject(t, origin)
	store, err := NewStore(t.TempDir())
	testutil.FailErr(t, "store", err)
	results := publishComposedResults(t, store, origin)

	for projectName, change := range map[string]func(t *testing.T, project string){
		unchangedProject: func(*testing.T, string) {},
		"edited since": func(t *testing.T, project string) {
			testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(project, "text.txt"), []byte(strings.Replace(composedText, "four", "FOUR", 1)), 0o644))
			testutil.FailErr(t, "remove", os.Remove(filepath.Join(project, "folder", "second.txt")))
		},
		"folder moved behind a link": func(t *testing.T, project string) {
			testutil.FailErr(t, "move", os.Rename(filepath.Join(project, "folder"), filepath.Join(project, "moved")))
			testutil.FailErr(t, "link", os.Symlink("moved", filepath.Join(project, "folder")))
		},
	} {
		t.Run(projectName, func(t *testing.T) {
			t.Parallel()
			project := t.TempDir()
			seedComposedProject(t, project)
			change(t, project)
			for i, first := range results {
				for j, second := range results {
					// Every pair lands on the unchanged project, and every fourth with a third result.
					order := []composedResult{first, second}
					if (i+j)%4 == 0 {
						order = append(order, results[(i+2*j+1)%len(results)])
					} else if projectName != unchangedProject {
						continue
					}
					compareWithPromotion(t, store, project, order)
				}
			}
		})
	}
}

func compareWithPromotion(t *testing.T, store *Store, project string, order []composedResult) {
	t.Helper()
	var names []string
	for _, result := range order {
		names = append(names, result.name)
	}
	name := strings.Join(names, ", ")
	landed := t.TempDir()
	copyComposedProject(t, project, landed)
	promoter := func(dir string) *Promoter {
		pr, err := NewPromoter(PromoterConfig{Store: store, TargetRoots: map[string]string{"primary": dir}, PrimaryRoot: "primary"})
		testutil.FailErr(t, "promoter", err)
		return pr
	}
	before := composedSnapshot(t, project)
	composition := NewComposition(map[string]string{"primary": project}, CompositionLimits{Files: 1000, Bytes: 1 << 20})
	promotion := promoter(landed)
	for _, result := range order {
		want, wantErr := promotion.Preview(t.Context(), PreviewRequest{CheckpointID: result.manifest.CheckpointID})
		if wantErr == nil && len(want.Conflicts) == 0 {
			wantErr = applyComposedResult(t, promotion, want)
		}
		got, gotErr := composition.Add(t.Context(), result.manifest, store)
		if (wantErr == nil) != (gotErr == nil) {
			t.Fatalf("%s: at %s the promotion ended with %v and the composition with %v", name, result.name, wantErr, gotErr)
		}
		if wantErr != nil {
			return
		}
		if w, g := composedConflicts(want), composedConflicts(got); w != g {
			t.Fatalf("%s: at %s the promotion conflicts on %s and the composition on %s", name, result.name, w, g)
		}
	}
	composed := map[string]string{}
	testutil.FailErr(t, "read "+name, readComposition(composition.tree, ".", composed))
	if want := composedSnapshot(t, landed); !maps.Equal(composed, want) {
		t.Fatalf("%s:\ncomposed %q\nlanded   %q", name, composed, want)
	}
	if !maps.Equal(before, composedSnapshot(t, project)) {
		t.Fatalf("%s: composing changed the project", name)
	}
}

// readComposition reads below a directory as the next preview would.
func readComposition(view targetView, directory string, into map[string]string) error {
	names, err := view.childNames(layeredfs.QualifiedPath{RootID: "primary", Rel: directory})
	if err != nil {
		return err
	}
	for _, name := range names {
		rel := filepath.Join(directory, name)
		held, err := view.observeTarget(layeredfs.QualifiedPath{RootID: "primary", Rel: rel})
		if err != nil {
			return err
		}
		detail := held.LinkTarget
		if held.Kind == layeredfs.EntryRegular {
			body, err := view.readObservedTarget(held)
			if err != nil {
				return err
			}
			detail = string(body)
		}
		into[rel] = composedEntry(held.Mode, detail)
		if held.Kind == layeredfs.EntryDirectory {
			if err := readComposition(view, rel, into); err != nil {
				return err
			}
		}
	}
	return nil
}

// A preview of some paths says of them what a preview of the whole result says.
func TestAPreviewOfSomePathsAgreesWithTheWhole(t *testing.T) {
	origin := t.TempDir()
	seedComposedProject(t, origin)
	store, err := NewStore(t.TempDir())
	testutil.FailErr(t, "store", err)
	results := publishComposedResults(t, store, origin)
	compared := 0
	for _, landed := range results {
		project := t.TempDir()
		copyComposedProject(t, origin, project)
		promoter, err := NewPromoter(PromoterConfig{Store: store, TargetRoots: map[string]string{"primary": project}, PrimaryRoot: "primary"})
		testutil.FailErr(t, "promoter", err)
		preview, err := promoter.PreviewManifest(t.Context(), landed.manifest, nil)
		testutil.FailErr(t, "preview "+landed.name, err)
		testutil.FailErr(t, "land "+landed.name, applyComposedResult(t, promoter, preview))
		for _, result := range results {
			whole, err := promoter.PreviewManifest(t.Context(), result.manifest, nil)
			testutil.FailErr(t, "preview "+result.name, err)
			for _, entry := range result.manifest.Entries {
				some, err := promoter.PreviewManifest(t.Context(), result.manifest.Keeping(func(path layeredfs.QualifiedPath) bool { return path == entry.Path }), nil)
				testutil.FailErr(t, "preview a path of "+result.name, err)
				if want, got := composedOutcome(whole, entry.Path), composedOutcome(some, entry.Path); got != want {
					t.Errorf("%s after %s: %s alone gives %s, with the rest %s", result.name, landed.name, entry.Path.Rel, got, want)
				}
				compared++
			}
		}
	}
	if compared < 400 {
		t.Fatalf("compared only %d paths", compared)
	}
}

func composedOutcome(preview *PromotionPreview, path layeredfs.QualifiedPath) string {
	for _, conflict := range preview.Conflicts {
		if conflict.Path == path {
			return fmt.Sprintf("conflict %s %v", conflict.Kind, conflict.Hunks)
		}
	}
	for _, change := range preview.PlannedChanges {
		if change.Path == path {
			linked := layeredfs.QualifiedPath{}
			if change.HardLinkSource != nil {
				linked = *change.HardLinkSource
			}
			return fmt.Sprintf("%s %v %q%s%s", change.Action, change.Mode, change.MergedBytes, change.LinkTarget, linked.Rel)
		}
	}
	return "no change"
}

func TestCompositionOverItsLimitSaysHowLargeItWouldBe(t *testing.T) {
	origin := t.TempDir()
	seedComposedProject(t, origin)
	store, err := NewStore(t.TempDir())
	testutil.FailErr(t, "store", err)
	for _, result := range publishComposedResults(t, store, origin) {
		files, bytes := len(result.manifest.Entries), int64(0)
		for _, entry := range result.manifest.Entries {
			bytes += entry.Final.Size
		}
		roots := map[string]string{"primary": origin}
		_, err = NewComposition(roots, CompositionLimits{Files: files - 1, Bytes: bytes}).Add(t.Context(), result.manifest, store)
		var tooLarge *CompositionTooLargeError
		if !errors.As(err, &tooLarge) || tooLarge.Files != files {
			t.Errorf("%s with room for one file less: %v, want its %d files", result.name, err, files)
		}
		if _, err = NewComposition(roots, CompositionLimits{Files: files, Bytes: bytes}).Add(t.Context(), result.manifest, store); err != nil {
			t.Errorf("%s within the limit: %v", result.name, err)
		}
	}
}

type composedResult struct {
	name     string
	manifest Manifest
}

// publishComposedResults publishes one checkpoint per kind of change a result can make.
func publishComposedResults(t *testing.T, store *Store, origin string) []composedResult {
	t.Helper()
	at := func(rel string) layeredfs.QualifiedPath {
		return layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
	}
	write := func(rel, body string) func(*layeredfs.Core) error {
		return func(core *layeredfs.Core) error {
			_, err := core.WriteFile(at(rel), []byte(body), 0o644)
			return err
		}
	}
	mode := func(rel string, perm fs.FileMode) func(*layeredfs.Core) error {
		return func(core *layeredfs.Core) error {
			_, err := core.SetAttr(at(rel), layeredfs.SetAttrRequest{Mode: &perm})
			return err
		}
	}
	removeAll := func(rel string) func(*layeredfs.Core) error {
		return func(core *layeredfs.Core) error { return core.RemoveAll(at(rel)) }
	}
	mkdir := func(rel string) func(*layeredfs.Core) error {
		return func(core *layeredfs.Core) error {
			_, err := core.Mkdir(at(rel), 0o755)
			return err
		}
	}
	link := func(target, rel string) func(*layeredfs.Core) error {
		return func(core *layeredfs.Core) error {
			_, err := core.Symlink(target, at(rel))
			return err
		}
	}
	kinds := []struct {
		name  string
		steps []func(*layeredfs.Core) error
	}{
		{"edit the first line", []func(*layeredfs.Core) error{write("text.txt", strings.Replace(composedText, "one", "ONE", 1))}},
		{"edit the last line", []func(*layeredfs.Core) error{write("text.txt", strings.Replace(composedText, "seven", "SEVEN", 1))}},
		{"edit the first line otherwise", []func(*layeredfs.Core) error{write("text.txt", strings.Replace(composedText, "one", "first", 1))}},
		{"remove the text", []func(*layeredfs.Core) error{removeAll("text.txt")}},
		{"make the text executable", []func(*layeredfs.Core) error{mode("text.txt", 0o755)}},
		{"turn the text into a link", []func(*layeredfs.Core) error{removeAll("text.txt"), link("folder/first.txt", "text.txt")}},
		{"turn the text into a folder", []func(*layeredfs.Core) error{removeAll("text.txt"), mkdir("text.txt"), write("text.txt/inside.txt", "inside\n")}},
		{"add a file", []func(*layeredfs.Core) error{write("added.txt", "added\n")}},
		{"add that file otherwise", []func(*layeredfs.Core) error{write("added.txt", "other\n")}},
		{"add a file in new folders", []func(*layeredfs.Core) error{mkdir("new"), mkdir("new/deep"), write("new/deep/file.txt", "deep\n")}},
		{"add an empty folder", []func(*layeredfs.Core) error{mkdir("new")}},
		{"edit in the folder", []func(*layeredfs.Core) error{write("folder/first.txt", "FIRST\n")}},
		{"add to the folder", []func(*layeredfs.Core) error{write("folder/third.txt", "third\n")}},
		{"remove from the folder", []func(*layeredfs.Core) error{removeAll("folder/second.txt")}},
		{"remove the folder", []func(*layeredfs.Core) error{removeAll("folder")}},
		{"turn the folder into a file", []func(*layeredfs.Core) error{removeAll("folder"), write("folder", "a file\n")}},
		{"empty the folder and fill it anew", []func(*layeredfs.Core) error{removeAll("folder"), mkdir("folder"), write("folder/anew.txt", "anew\n")}},
		{"close the folder to others", []func(*layeredfs.Core) error{mode("folder", 0o700)}},
		{"rename in the folder", []func(*layeredfs.Core) error{func(core *layeredfs.Core) error {
			return core.Rename(at("folder/first.txt"), at("folder/renamed.txt"))
		}}},
		{"add a file under two names", []func(*layeredfs.Core) error{write("name.txt", "shared\n"), func(core *layeredfs.Core) error {
			_, err := core.Link(at("name.txt"), at("same.txt"))
			return err
		}}},
	}
	out := make([]composedResult, 0, len(kinds))
	for i, kind := range kinds {
		core, err := layeredfs.New(layeredfs.Config{
			ViewID: fmt.Sprintf("composed-%d", i), BackingDir: t.TempDir(),
			Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: origin, IsPrimary: true}},
		})
		testutil.FailErr(t, "core", err)
		t.Cleanup(func() { _ = core.ReleaseView() })
		for _, step := range kind.steps {
			testutil.FailErr(t, kind.name, step(core))
		}
		publisher, err := NewPublisher(PublisherConfig{Core: core, Store: store, WorkerID: "w", TaskID: "t", ProjectID: "p"})
		testutil.FailErr(t, "publisher", err)
		id := fmt.Sprintf("cp-composed-%d", i)
		_, err = publisher.Publish(t.Context(), PublishRequest{CheckpointID: id, Trigger: TriggerWorkerCompletion})
		testutil.FailErr(t, "publish "+kind.name, err)
		manifest, err := store.LoadManifest(id)
		testutil.FailErr(t, "load "+kind.name, err)
		out = append(out, composedResult{name: kind.name, manifest: manifest})
	}
	return out
}

func applyComposedResult(t *testing.T, promoter *Promoter, preview *PromotionPreview) error {
	t.Helper()
	txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "composed"})
	testutil.FailErr(t, "begin", err)
	if _, err := txn.ApplyCheckpoint(t.Context(), promoter, ApplyRequest{TransactionID: "tx-" + uuid.NewString(), Preview: preview}); err != nil {
		return err
	}
	return txn.Commit()
}

func composedConflicts(preview *PromotionPreview) string {
	var out []string
	for _, conflict := range preview.Conflicts {
		out = append(out, pathKey(conflict.Path)+" "+string(conflict.Kind))
	}
	return strings.Join(out, ", ")
}

func seedComposedProject(t *testing.T, dir string) {
	t.Helper()
	testutil.FailErr(t, "folder", os.Mkdir(filepath.Join(dir, "folder"), 0o755))
	for rel, body := range map[string]string{
		"text.txt": composedText, "untouched.txt": "untouched\n", "folder/first.txt": "first\n", "folder/second.txt": "second\n",
	} {
		testutil.FailErr(t, "seed "+rel, os.WriteFile(filepath.Join(dir, rel), []byte(body), 0o644))
	}
}

func composedEntry(mode fs.FileMode, detail string) string {
	if mode&fs.ModeSymlink != 0 {
		return "link " + detail
	}
	return mode.String() + " " + detail
}

func walkComposedProject(t *testing.T, dir string, visit func(rel string, info fs.FileInfo, detail string)) {
	t.Helper()
	testutil.FailErr(t, "walk", filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == dir {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		var detail string
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			detail, err = os.Readlink(path)
		case info.Mode().IsRegular():
			var body []byte
			body, err = os.ReadFile(path)
			detail = string(body)
		}
		visit(rel, info, detail)
		return err
	}))
}

func composedSnapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	walkComposedProject(t, dir, func(rel string, info fs.FileInfo, detail string) { out[rel] = composedEntry(info.Mode(), detail) })
	return out
}

func copyComposedProject(t *testing.T, from, to string) {
	t.Helper()
	walkComposedProject(t, from, func(rel string, info fs.FileInfo, detail string) {
		path := filepath.Join(to, rel)
		switch {
		case info.IsDir():
			testutil.FailErr(t, "copy folder", os.Mkdir(path, info.Mode().Perm()))
		case info.Mode()&fs.ModeSymlink != 0:
			testutil.FailErr(t, "copy link", os.Symlink(detail, path))
		default:
			testutil.FailErr(t, "copy file", os.WriteFile(path, []byte(detail), info.Mode().Perm()))
		}
	})
}
