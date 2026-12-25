package commandmode

import (
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/commandsurface/commandsurfacetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFindUnwatchable(t *testing.T) {
	for source, want := range map[string]Unwatchable{
		"cat a.txt | sort | uniq -c":            {},
		"git status --porcelain":                {},
		"git -C sub log --oneline":              {},
		"pytest -q tests":                       {},
		"env -i A=1 cat a.txt":                  {},
		"find . -name '*.go' -exec wc -l {} +":  {},
		"check() { cat a.txt; }; check":         {},
		"$TOOL a.txt":                           {},
		"date":                                  {UnwatchableNoDependencyModel, "date"},
		"cat a.txt; echo $(date)":               {UnwatchableNoDependencyModel, "date"},
		"env":                                   {UnwatchableNoDependencyModel, "env"},
		"env A=1 date":                          {UnwatchableNoDependencyModel, "date"},
		"find . -mmin -5":                       {UnwatchableNoDependencyModel, "find"},
		"git log --since=yesterday":             {UnwatchableNoDependencyModel, "git log"},
		"rg --json needle":                      {UnwatchableNoDependencyModel, "rg"},
		"go test ./...":                         {UnwatchableExternalExecution, "go"},
		"cat a.txt | ./filter":                  {UnwatchableExternalExecution, "./filter"},
		"sqlite3 records.db 'SELECT 1'":         {UnwatchableRecordsAccess, "sqlite3"},
		"rm \"$x\"":                             {UnwatchableMutation, "rm"},
		"sed -i s/a/b/ a.txt":                   {UnwatchableMutation, "sed"},
		"cat list | xargs rm":                   {UnwatchableMutation, "rm"},
		"curl https://example.com":              {UnwatchableNetwork, "curl"},
		"if [[ -f a.txt ]]; then git fetch; fi": {UnwatchableMutation, "git fetch"},
	} {
		program, err := commandsurfacetest.Admit(t, []byte(source), commandsurface.ParseOptions{SourceName: "fixture.pw"})
		testutil.FailErr(t, "parse "+source, err)
		var got Unwatchable
		if found := FindUnwatchable(t.Context(), program.View(t).Statements); found != nil {
			got = *found
		}
		if got != want {
			t.Errorf("%s: %+v, want %+v", source, got, want)
		}
	}
}
