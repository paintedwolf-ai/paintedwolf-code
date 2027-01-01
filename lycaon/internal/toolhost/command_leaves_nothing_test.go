package toolhost

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func folderEntries(t *testing.T, dir string) []string {
	t.Helper()
	var names []string
	testutil.FailErr(t, "list folder", filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err == nil {
			names = append(names, strings.TrimPrefix(path, dir)+" "+entry.Type().String())
		}
		return err
	}))
	return names
}

// Every command that the catalog lets write is run with its own example, its
// paths moved into a folder that does not exist. What fails must leave the
// worker's folder as it was. Commands that need a network or start a program
// of the device are not reached here; their output files go through the same
// redirect and destination as the others.
func TestAFailedWritingCommandLeavesTheFolderAsItWas(t *testing.T) {
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "read the command catalog", err)
	f := newWriteLegProgram(t, "job-nothing-left", nil)
	ran := 0
	for _, spec := range catalog.Commands {
		programs := failingPrograms(t, spec)
		for i, source := range programs {
			testutil.FailErr(t, "empty the folder", emptyFolder(f.Dir))
			testutil.FailErr(t, "write a file", os.WriteFile(filepath.Join(f.Dir, "main.txt"), []byte("text\n"), 0o644))
			before := folderEntries(t, f.Dir)
			outcome, _ := f.RunToCompletion(t, source)
			failed := outcome.Status != 0 || outcome.Refusal != nil
			if after := folderEntries(t, f.Dir); failed && !slices.Equal(after, before) {
				t.Errorf("%s failed and left %v, want %v", source, after, before)
			}
			if i == 0 && !failed {
				t.Errorf("%s wrote into a folder that does not exist", source)
			}
			ran++
		}
	}
	if ran == 0 {
		t.Fatal("the catalog names no writing command")
	}
}

// failingPrograms are the example of a writing command with its output sent
// into a missing folder, then the example with every option that can take part
// in a write, on paths that do not exist.
func failingPrograms(t *testing.T, spec toolcontract.CommandSpecification) []string {
	t.Helper()
	var example struct {
		Program string `json:"program"`
	}
	testutil.FailErr(t, "read the example of "+spec.Name, json.Unmarshal(spec.Example, &example))
	moved := strings.ReplaceAll(example.Program, " ./", " ./absent/")
	var writing []toolcontract.EffectRequirement
	for _, effect := range spec.Effects {
		if slices.Contains(effect.Requires, "write") && !slices.Contains(effect.Requires, "egress") && !slices.Contains(effect.Requires, "external-exec") {
			writing = append(writing, effect)
		}
	}
	if len(writing) == 0 {
		return nil
	}
	programs := []string{example.Program + " > ./absent/out", moved}
	always := len(writing) == len(spec.Effects)
	for _, effect := range writing {
		options, operands := []string{effect.Mode}, 1
		for _, when := range effect.When {
			options = append(options, when.AnyOption...)
			operands = max(operands, when.MinOperands)
		}
		paths := ""
		if operands > 1 || !strings.Contains(moved, " ./absent/") {
			paths = strings.Repeat(" ./absent/file", operands)
		}
		programs = append(programs, moved+paths)
		for _, form := range spec.Forms {
			if !always && !slices.ContainsFunc(form.Spellings, func(s string) bool { return slices.Contains(options, s) }) {
				continue
			}
			option := " " + form.Spellings[0]
			switch {
			case form.Arity > 0 && form.Writes:
				option += " ./absent/out"
			case form.Arity > 0 && len(form.SampleValues) > 0:
				value := form.SampleValues[0]
				if strings.Contains(value, " ") {
					value = "'" + value + "'"
				}
				option += " " + value
			}
			programs = append(programs, strings.Replace(moved, spec.Name, spec.Name+option, 1)+paths)
		}
	}
	return programs
}

func emptyFolder(dir string) error {
	entries, err := os.ReadDir(dir)
	for _, entry := range entries {
		err = errors.Join(err, os.RemoveAll(filepath.Join(dir, entry.Name())))
	}
	return err
}

// A root folder is an ordinary existing folder to a command that names it.
func TestCommandsAcceptARootFolderByName(t *testing.T) {
	f := newWriteLegProgram(t, "job-root-by-name", nil)
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(f.Dir, "main.txt"), []byte("text\n"), 0o644))
	for _, root := range []string{`.`, `"$scratch"`} {
		for _, source := range []string{
			`mkdir -p ` + root,
			`mkdir -p ` + root + ` && cat main.txt > ` + root + `/copy.txt && rm ` + root + `/copy.txt`,
			`ls ` + root,
			`find ` + root + ` -maxdepth 0`,
			`touch ` + root,
			`chmod 755 ` + root,
		} {
			if outcome, _ := f.RunToCompletion(t, source); outcome.Status != 0 || outcome.Refusal != nil || outcome.Stderr != "" {
				t.Errorf("%s: status %d, refusal %+v, stderr %q", source, outcome.Status, outcome.Refusal, outcome.Stderr)
			}
		}
		owner := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
		source := `chown ` + owner + ` ` + root + ` && chmod 700 ` + root + ` && touch -t 203001020304 main.txt ` + root + ` && stat -c '%a %u:%g %Y' ` + root
		outcome, _ := f.RunToCompletion(t, source)
		info, err := os.Stat(filepath.Join(f.Dir, "main.txt"))
		testutil.FailErr(t, "read the file's time", err)
		if want := fmt.Sprintf("700 %s %d\n", owner, info.ModTime().Unix()); outcome.Stdout != want || info.ModTime().Year() != 2030 {
			t.Errorf("%s printed %q, want %q: %+v", source, outcome.Stdout, want, outcome)
		}
		// Whether or not the platform allows the date, the root stays the folder it was.
		if outcome, _ := f.RunToCompletion(t, `touch -t 200001020304 `+root+`; ls `+root); outcome.Status != 0 || outcome.Refusal != nil {
			t.Errorf("root %s was lost after an early date: %+v", root, outcome)
		}
	}
}
