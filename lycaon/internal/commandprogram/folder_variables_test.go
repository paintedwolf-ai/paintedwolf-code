package commandprogram

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/commandsurface/commandsurfacetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestShellVariablesSeededUnexportedAndFollowBashSemantics(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	run := func(program string) (*evalFixture, ProgramOutcome) {
		f := newEvalFixture(t)
		f.ports.Environment = []string{"SCRATCH_DIR=/state/scratch/s1"}
		f.ports.ShellVariables = map[string]string{
			"api":          "/work/payments-api",
			"grafana_dash": "/work/Grafana Dash",
			"scratch":      "/state/scratch/s1",
			"output":       "/state/output/s1",
		}
		out, err := f.run(t, ctx, program)
		testutil.FailErr(t, "run "+program, err)
		return f, out
	}

	// 1. Double-quoted expansion, ${api}/x, ${api%/}, subshell inheritance, reassignment.
	f, out := run(`echo "$api"; echo "${api}/x"; echo "${api%/}"; ( echo "$api" ); api=/override; echo "$api"`)
	if out.Status != 0 {
		t.Fatalf("status = %d, want 0", out.Status)
	}
	wantLines := []string{
		"/work/payments-api",
		"/work/payments-api/x",
		"/work/payments-api",
		"/work/payments-api",
		"/override",
	}
	if got := strings.Split(strings.TrimSpace(f.stdout.String()), "\n"); !slices.Equal(got, wantLines) {
		t.Fatalf("stdout = %q, want %q", got, wantLines)
	}

	// 2. Next program does NOT inherit reassignment or export.
	f2, _ := run(`echo "$api"`)
	if got := strings.TrimSpace(f2.stdout.String()); got != "/work/payments-api" {
		t.Fatalf("next program api = %q, want /work/payments-api", got)
	}

	// 3. Unquoted variable with space splits into fields, as in Bash.
	f3, _ := run(`echo $grafana_dash/x`)
	if len(f3.log.calls) != 1 || !slices.Equal(f3.log.calls[0].argv, []string{"echo", "/work/Grafana", "Dash/x"}) {
		t.Fatalf("unquoted space split argv = %+v, want [echo /work/Grafana Dash/x]", f3.log.calls)
	}

	// 4. Child environment does NOT contain unexported folder variables, but DOES contain SCRATCH_DIR.
	f4, _ := run(`fail 0`)
	if len(f4.log.calls) != 1 {
		t.Fatalf("expected 1 external call, got %d", len(f4.log.calls))
	}
	env4 := f4.log.calls[0].environment
	if !slices.Contains(env4, "SCRATCH_DIR=/state/scratch/s1") {
		t.Fatalf("expected SCRATCH_DIR in child env, got %v", env4)
	}
	for _, entry := range env4 {
		if strings.HasPrefix(entry, "api=") || strings.HasPrefix(entry, "grafana_dash=") || strings.HasPrefix(entry, "scratch=") || strings.HasPrefix(entry, "output=") {
			t.Fatalf("unexported folder variable leaked into child env: %q", entry)
		}
	}

	// 5. After `export api`, child environment DOES contain api=/work/payments-api.
	f5, _ := run(`export api; fail 0`)
	if len(f5.log.calls) != 1 {
		t.Fatalf("expected 1 external call, got %d", len(f5.log.calls))
	}
	if !slices.Contains(f5.log.calls[0].environment, "api=/work/payments-api") {
		t.Fatalf("expected exported api in child env, got %v", f5.log.calls[0].environment)
	}

	// 6. Custom IFS=/ splits unquoted $api on '/' (proving executable source
	// was not pre-substituted with a literal path).
	f6, _ := run(`IFS=/; echo $api`)
	if len(f6.log.calls) != 1 || !slices.Equal(f6.log.calls[0].argv, []string{"echo", "work", "payments-api"}) {
		t.Fatalf("IFS=/ split argv = %+v, want [echo work payments-api]", f6.log.calls)
	}
}

func TestShellFolderVariableTakesPrecedenceOverSameNamedSecret(t *testing.T) {
	f := newEvalFixture(t)
	f.ports.ShellVariables = map[string]string{"api": "/work/api"}
	f.ports.SecretBindings = map[string]string{"api": "fixture-secret-reference", "API_KEY": "fixture-unshared-reference"}

	result, err := f.run(t, t.Context(), `echo "$api"; echo "$API_KEY"`)
	testutil.FailErr(t, "run with folder and secret variables", err)
	if got := strings.TrimSpace(f.stdout.String()); result.Status != 0 || got != "/work/api\nfixture-unshared-reference" {
		t.Fatalf("status = %d, output = %q", result.Status, got)
	}
}

// TestResolvedProgramsExpandToTheSameFields holds for every place that can
// hold a reference and for folder names that quoting treats differently: what
// the readers before a run are given does what the program itself does.
func TestResolvedProgramsExpandToTheSameFields(t *testing.T) {
	t.Parallel()
	type observed struct {
		Fields    [][]string
		Input     []string
		Variables [][]string
		Output    string
		Published map[string]string
		Status    int
		Failed    bool
	}
	run := func(t *testing.T, program string, variables map[string]string) observed {
		t.Helper()
		f := newEvalFixture(t)
		f.ports.ShellVariables = variables
		f.log.bindings.Input = fakeInput{variables["folder"]: "from the folder\n"}
		out, err := f.run(t, t.Context(), program)
		seen := observed{Output: f.stdout.String(), Published: f.publication.published, Status: out.Status, Failed: err != nil}
		for _, call := range f.log.calls {
			seen.Fields, seen.Input, seen.Variables = append(seen.Fields, call.argv), append(seen.Input, call.stdin), append(seen.Variables, call.environment)
		}
		return seen
	}
	// These stay as written, which is always safe: an escaped dollar sign is no reference,
	// some forms may write any variable, and a reference inside a parameter operation,
	// arithmetic, a subscript or a here-document is left to the program itself.
	neverResolved := []string{
		`echo \@`, `@ x`, `eval 'echo @'`, `export "x=@"; fail 0`, `x=(a b); x[@]=c; echo "${x[0]}"`,
		"cat <<END\n@ b\nEND", "cat <<END\n${x:-@}\nEND", `echo ${x:-@}`, `echo "${x:-@}"`,
		`x=/w/w; echo ${x#@}`, `x=/w/w; echo ${x/@/z}`, `x=/w/w; echo "${x//@/z}"`, `x=abc; echo ${x/b/@}`,
		`x=(a b); echo ${x[@]}`, `x=abc; echo ${x:@}`, `x=abc; echo ${x:0:@}`,
		`echo $(( @ ))`, `echo $(( -@ ))`, `echo $(( 4@ + 1 ))`, `echo $(( 1 + @ ))`, `(( @ )); echo $?`,
	}
	for _, form := range commandsurfacetest.ReferenceForms() {
		t.Run(form, func(t *testing.T) {
			t.Parallel()
			resolvedOnce := false
			for _, reference := range []string{`$folder`, `${folder}`, `"$folder"`} {
				program := strings.ReplaceAll(form, commandsurfacetest.Reference, reference)
				for _, folder := range []string{"/w", "/a b", "/a,b", "/it's", `/a"b$c\d` + "`e", "/x}y", "/~z", "/[ab]*", "/a\nb"} {
					variables := map[string]string{"folder": folder}
					resolved, changed := commandsurface.ResolveFolderVariables(t.Context(), program, variables)
					if !changed {
						if resolved != program {
							t.Errorf("%q with %q reported unchanged but returned %q", program, folder, resolved)
						}
						continue
					}
					resolvedOnce = true
					if want, got := run(t, program, variables), run(t, resolved, variables); !reflect.DeepEqual(got, want) {
						t.Errorf("%q with %q is checked as %q, which does %+v instead of %+v", program, folder, resolved, got, want)
					}
				}
			}
			if resolvedOnce == slices.Contains(neverResolved, form) {
				t.Errorf("a folder was resolved = %v, want %v", resolvedOnce, !resolvedOnce)
			}
		})
	}
}
