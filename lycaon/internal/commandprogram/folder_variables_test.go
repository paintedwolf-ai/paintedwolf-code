package commandprogram

import (
	"slices"
	"strings"
	"testing"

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
