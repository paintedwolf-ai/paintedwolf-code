package tools_test

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// Every way to write a place in a capability request names the place a command
// of the same call would find under that name, in each field and shape.
func TestRequestedPathsAreThoseOfTheCallsFolder(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	app, docs, branch, scratch := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	roots := []projectroot.RootRef{
		{ID: "app", Path: app, Label: "app", Variable: "app", IsPrimary: true},
		{ID: "docs", Path: docs, Label: "docs", Variable: "docs"},
	}
	chat := tools.ToolContext{
		Source: tools.InvocationSource{ActiveRootID: "app", Roots: roots},
		Host:   tools.InvocationHost{SessionScratchDir: scratch},
	}
	worker := chat
	worker.Source.WorkerBranchRoot = branch
	branches, err := projectroot.BranchRootPaths(branch, roots)
	testutil.FailErr(t, "branch folders", err)
	noFolders := tools.ToolContext{Host: tools.InvocationHost{SessionScratchDir: scratch}}

	cases := []struct {
		name  string
		tc    tools.ToolContext
		cwd   string
		entry string
		want  string
	}{
		{"absolute", chat, "", "/srv/data", "/srv/data"},
		{"active folder", chat, "", "lib/board.js", filepath.Join(app, "lib/board.js")},
		{"named working folder", chat, "@docs/guide", "intro.md", filepath.Join(docs, "guide/intro.md")},
		{"variable working folder", chat, "$docs", "intro.md", filepath.Join(docs, "intro.md")},
		{"beside the folder", chat, "", "../shared", filepath.Join(filepath.Dir(app), "shared")},
		{"label", chat, "lib", "@docs/intro.md", filepath.Join(docs, "intro.md")},
		{"variable", chat, "lib", "$docs/intro.md", filepath.Join(docs, "intro.md")},
		{"above a label", chat, "lib", "@docs/../shared", filepath.Join(filepath.Dir(docs), "shared")},
		{"folder that looks like a label", chat, "", "@types/node", filepath.Join(app, "@types/node")},
		{"scratch", chat, "", "@scratch/out", filepath.Join(scratch, "out")},
		{"home", chat, "", "~/.config/tool", filepath.Join(home, ".config/tool")},
		{"home variable", chat, "", "$HOME/.config/tool", filepath.Join(home, ".config/tool")},
		{"file that starts with a tilde", chat, "", "~old", filepath.Join(app, "~old")},
		{"folder named like a variable", chat, "", "./$id/page.js", filepath.Join(app, "$id/page.js")},
		{"name inside the path", chat, "", "routes/$id", filepath.Join(app, "routes/$id")},
		{"worker", worker, "", "lib/board.js", filepath.Join(branches[0], "lib/board.js")},
		{"worker label", worker, "", "@docs/intro.md", filepath.Join(branches[1], "intro.md")},
		{"chat without folders", noFolders, "", "out", filepath.Join(scratch, "out")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			place := func(entry string) (string, bool) { return tools.RequestedPath(tc.tc, tc.cwd, entry) }
			for shape, value := range map[string]any{"text": tc.entry, "list": []any{tc.entry}} {
				for _, field := range []string{"read_path", "write_root", "socket_paths"} {
					if field == "socket_paths" && shape == "text" {
						continue
					}
					args := map[string]any{"capability_request": map[string]any{field: value}}
					got, reject := capabilityrequest.ParseCapabilityRequest(capabilityrequest.CanonicalArguments(args, place))
					if reject != nil {
						t.Fatalf("%s as %s: %+v", field, shape, reject)
					}
					paths := slices.Concat(got.ReadPaths, got.WriteRoots, got.SocketPaths)
					if !reflect.DeepEqual(paths, []string{tc.want}) {
						t.Errorf("%s as %s = %v, want %s", field, shape, paths, tc.want)
					}
				}
			}
			args := map[string]any{"capability_request": map[string]any{"write_root": tc.entry + "/"}}
			got, reject := capabilityrequest.ParseCapabilityRequest(capabilityrequest.CanonicalArguments(args, place))
			if reject != nil || !reflect.DeepEqual(got.DirectoryWriteRoots, []string{tc.want}) {
				t.Errorf("folder mark lost: %+v, %+v", got, reject)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(app, "lib")); !os.IsNotExist(err) {
		t.Fatal("reading a request made a folder")
	}
}

// A name that stands for no folder is refused: taken for a file name it would
// show one place while a shell opens another.
func TestRequestedPathsRefuseNamesWithoutAFolder(t *testing.T) {
	tc := tools.ToolContext{Source: tools.InvocationSource{ActiveRootID: "app", Roots: []projectroot.RootRef{
		{ID: "app", Path: t.TempDir(), Label: "app", Variable: "app", IsPrimary: true},
	}}}
	place := func(entry string) (string, bool) { return tools.RequestedPath(tc, "", entry) }
	for entry, problem := range map[string]string{
		"$BUILD_DIR/out": "unknown_name", "${BUILD_DIR}/out": "unknown_name", "$BUILD_DIR": "unknown_name",
		"$1/out": "unknown_name", "${1}/out": "unknown_name", "${BUILD_DIR:-build}/out": "unknown_name", "$(pwd)/out": "unknown_name",
		"$scratch/out": "no_session_folder", "@scratch/out": "no_session_folder", "@output/log": "no_session_folder",
	} {
		for _, field := range []string{"read_path", "write_root", "socket_paths"} {
			args := map[string]any{"capability_request": map[string]any{field: []any{entry}}}
			_, reject := capabilityrequest.ParseCapabilityRequest(capabilityrequest.CanonicalArguments(args, place))
			if reject == nil || reject.Data["path_problem"] != problem || reject.Data["requested_path"] != entry {
				t.Errorf("%s %s: %+v", field, entry, reject)
			}
		}
	}
}

// A refused entry carries the field, the entry and what is wrong with it.
func TestUnusableRequestedPathsNameTheEntryAndItsProblem(t *testing.T) {
	nowhere := func(string) (string, bool) { return "", false }
	for problem, entry := range map[string]any{
		"not_text": float64(4), "empty": " ", "characters": "a\x00b", "no_folder": "lib/board.js",
		"too_long": "/" + string(slices.Repeat([]byte("a"), 1024)),
	} {
		for _, field := range []string{"read_path", "write_root", "socket_paths"} {
			if field == "socket_paths" && problem == "not_text" {
				continue
			}
			args := map[string]any{"capability_request": map[string]any{field: []any{entry}}}
			_, reject := capabilityrequest.ParseCapabilityRequest(capabilityrequest.CanonicalArguments(args, nowhere))
			if reject == nil || reject.Data["path_problem"] != problem || reject.Data["field"] != "capability_request."+field {
				t.Fatalf("%s %s: %+v", field, problem, reject)
			}
			named, shown := reject.Data["requested_path"].(string)
			if wanted := problem == "characters" || problem == "no_folder"; shown != wanted || shown && named == "" {
				t.Errorf("%s %s names %q", field, problem, named)
			}
		}
	}
}
