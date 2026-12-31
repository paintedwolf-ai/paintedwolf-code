package commands

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// inPlaceEdits changes the name in a YAML file to "new", once per dialect of
// each program that edits in place.
var inPlaceEdits = map[string][]string{
	"sed": {"sed -i s/old/new/"},
	"yq":  {`yq -i '.name = "new"'`, `yq -y -i '.name = "new"'`},
}

// editsInPlace lists the catalog's programs with an in-place option that
// selects a writing mode.
func editsInPlace(t *testing.T) []string {
	t.Helper()
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "read the command catalog", err)
	var names []string
	for _, command := range catalog.Commands {
		if slices.ContainsFunc(command.Forms, func(form toolcontract.OptionForm) bool {
			return slices.Contains(form.Spellings, "--in-place") && slices.ContainsFunc(command.Effects, func(effect toolcontract.EffectRequirement) bool {
				return slices.Contains(form.Spellings, effect.Mode) && slices.Contains(effect.Requires, "write")
			})
		}) {
			names = append(names, command.Name)
		}
	}
	if len(names) == 0 {
		t.Fatal("the catalog marks no program as editing in place")
	}
	return names
}

// An in-place edit keeps the file's encoding, byte order mark and line
// endings, whichever program makes it. Every program edits a scratch file; yq
// also edits a project file, whose open document takes its result as text.
func TestInPlaceEditsKeepTheFileEncoding(t *testing.T) {
	const text = "name: old\nnote: Grüße 😀\nratio: 3.10\n"
	seed, edited := map[string][]byte{}, map[string]string{}
	var program []string
	for _, encoding := range []string{textfile.UTF8, textfile.UTF8BOM, textfile.UTF16LEBOM, textfile.UTF16BEBOM} {
		for _, eol := range []string{"\n", "\r\n"} {
			content := strings.ReplaceAll(text, "\n", eol)
			id := fmt.Sprintf("%s-%d", encoding, len(eol))
			want := id + "-want.yaml"
			seed[id+".yaml"] = testutil.EncodeTextFixture(t, content, encoding)
			seed[want] = testutil.EncodeTextFixture(t, strings.Replace(content, "old", "new", 1), encoding)
			for _, name := range editsInPlace(t) {
				if len(inPlaceEdits[name]) == 0 {
					t.Errorf("no in-place edit for %s", name)
				}
				for dialect, edit := range inPlaceEdits[name] {
					copied := fmt.Sprintf("%s-%d-%s.yaml", name, dialect, id)
					program = append(program,
						fmt.Sprintf(`cp %s.yaml "$TMPDIR/%s"`, id, copied),
						fmt.Sprintf(`%s "$TMPDIR/%s"`, edit, copied),
						fmt.Sprintf(`cmp %s "$TMPDIR/%s" || exit 1`, want, copied))
					if name == "yq" {
						seed[copied], edited[copied] = seed[id+".yaml"], want
						program = append(program, edit+" "+copied)
					}
				}
			}
		}
	}
	s := newProgramHost(t).program(t, strings.Join(program, "\n"), "")
	for file, raw := range seed {
		testutil.FailErr(t, "seed "+file, os.WriteFile(filepath.Join(s.dir, file), raw, 0o644))
	}
	testutil.FailErr(t, "prompt", s.prompt(t.Context()))
	if outcome := s.outcome(t, "program-1"); outcome.Status != 0 {
		t.Errorf("in-place edits = %+v", outcome)
	}
	for file, want := range edited {
		got, err := os.ReadFile(filepath.Join(s.dir, file))
		testutil.FailErr(t, "read "+file, err)
		if !bytes.Equal(got, seed[want]) {
			t.Errorf("%s holds %q, want %q", file, got, seed[want])
		}
	}
}
