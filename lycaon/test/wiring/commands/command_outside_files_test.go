//go:build darwin || linux

package commands

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// commandExample is a catalogued command's documented example and the files it
// runs on.
type commandExample struct {
	Program string                     `json:"program"`
	Status  int                        `json:"status"`
	Setup   map[string]json.RawMessage `json:"setup"`
}

func (e commandExample) seed(t *testing.T, folder string) {
	t.Helper()
	for name, raw := range e.Setup {
		path := filepath.Join(folder, name)
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o755))
		var body string
		var entry struct {
			Symlink   string `json:"symlink"`
			Directory bool   `json:"directory"`
		}
		if json.Unmarshal(raw, &body) == nil {
			testutil.FailErr(t, "seed file", os.WriteFile(path, []byte(body), 0o644))
			continue
		}
		testutil.FailErr(t, "decode setup", json.Unmarshal(raw, &entry))
		if entry.Directory {
			testutil.FailErr(t, "seed folder", os.MkdirAll(path, 0o755))
		} else if entry.Symlink != "" {
			testutil.FailErr(t, "seed link", os.Symlink(entry.Symlink, path))
		}
	}
}

// A command that opens a file outside the attached folders asks one person one
// question and then works. The commands and their files are the catalogued
// examples, with the files kept in another folder.
func TestEveryCommandAsksOnceForAFileOutside(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "load the command catalog", err)
	examples := map[string]commandExample{}
	var input commandExample
	for _, spec := range catalog.Commands {
		var example commandExample
		if len(spec.Example) == 0 || strings.HasPrefix(spec.Name, "git ") {
			continue
		}
		testutil.FailErr(t, "decode the example of "+spec.Name, json.Unmarshal(spec.Example, &example))
		if spec.Name == "cp" {
			input = example
		}
		if strings.Contains(example.Program, "./") {
			examples[spec.Name] = example
		}
	}
	for name, program := range map[string]string{
		"cp into the project":     "cp ./input copied",
		"cp a folder in":          "cp -r ./empty-dir copied",
		"cp a folder with files":  "cp -r ./ copied",
		"cp through a link":       "cp ./link copied",
		"cp several files":        "mkdir made && cp ./input ./link made",
		"tar a file from outside": "tar -cf made.tar ./input",
		"zip a file from outside": "zip made.zip ./input",
		"touch by a reference":    "touch -r ./input made.txt",
		"mv into the project":     "mv ./input moved",
		"mv a folder in":          "mv ./empty-dir moved",
		"hard link":               "ln ./input linked",
		"symbolic link":           "ln -s ./input linked",
		"clone a folder":          "git clone -q ./origin cloned",
		"output into a file":      "cat ./input > made.txt",
	} {
		examples[name] = commandExample{Program: program, Setup: input.Setup}
	}
	p := newProgramHost(t, gate.PostureBalanced)
	for name, example := range examples {
		for _, decline := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "/allow", true: "/decline"}[decline], func(t *testing.T) {
				outside, project := outsideCommandFolder(t), outsideCommandFolder(t)
				example.seed(t, outside)
				example.seed(t, project)
				if strings.Contains(example.Program, "./origin") {
					testutil.FailErr(t, "create repository", os.CopyFS(filepath.Join(outside, "origin"), os.DirFS(newSeededGitWorkDir(t))))
				}
				model := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
					Pattern: "run the program", ToolCalls: []llm.MockToolCall{{ID: "program-1", Name: "command", Args: map[string]any{"command": strings.ReplaceAll(example.Program, "./", outside+"/")}}}, FollowUpText: "Done.",
				}}})
				s := p.withClientAt(t, project, model, wire.CreateSessionRequest{}, "")
				s.h.SeedProgress(t, t.Context(), s.session)
				before := folderFiles(t, outside)
				kept := folderFiles(t, project)
				plans := answerEveryCard(t, s, decline, func() {})
				outcome := s.outcome(t, "program-1")
				changed := !maps.Equal(before, folderFiles(t, outside)) || !maps.Equal(kept, folderFiles(t, project))
				t.Logf("SEE|%s|%t|cards %d|status %d want %d|stop %s|changed %t|out %q|err %.200q", example.Program, decline, len(plans), outcome.Status, example.Status, outcome.StopCode, changed, outcome.Stdout, outcome.Stderr)
				if len(plans) != 1 {
					t.Errorf("%d approvals, want 1", len(plans))
				}
				if decline && (changed || outcome.Status == 0) {
					t.Errorf("a declined command went on: %+v", outcome)
				}
				if !decline && outcome.Status != example.Status {
					t.Errorf("an approved command did not work: %+v", outcome)
				}
			})
		}
	}
}
