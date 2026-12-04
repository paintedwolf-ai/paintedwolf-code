package commandsurface_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
)

func TestFindExpandedRetiredVariableSemantics(t *testing.T) {
	retired := map[string]struct{}{"my_app": {}}

	mustRefuse := []struct {
		name    string
		source  string
		wantRef string
	}{
		{"double quoted", `cat "$my_app/config.json"`, `$my_app`},
		{"unquoted", `cat $my_app/config.json`, `$my_app`},
		{"braced", `cat "${my_app}/config.json"`, `${my_app}`},
		{"param trim", `cat "${my_app%/}/config.json"`, `${my_app%/}`},
		{"param length", `echo "${#my_app}"`, `${#my_app}`},
		{"compound and", `touch marker && cat "$my_app/config.json"`, `$my_app`},
		{"compound semi", `touch marker; cat "$my_app/config.json"`, `$my_app`},
		{"compound pipe", `touch marker | cat "$my_app/config.json"`, `$my_app`},
		{"if body", `if true; then cat "$my_app/config.json"; fi`, `$my_app`},
		{"command subst", `echo $(cat "$my_app/config.json")`, `$my_app`},
		{"unquoted heredoc", "cat <<EOF\n$my_app/config.json\nEOF\n", `$my_app`},
		{"redirect target", `cat < "$my_app/config.json"`, `$my_app`},
		{"test expr", `[[ -f "$my_app/config.json" ]]`, `$my_app`},
		{"expand before assign", `cat "$my_app/config.json"; my_app=/tmp/local`, `$my_app`},
		{"self assign rhs", `my_app="$my_app/sub"`, `$my_app`},
		{"prefix assign does not shadow word", `my_app=/tmp/local echo "$my_app"`, `$my_app`},
		{"subshell assign does not leak", `(my_app=/tmp/local); echo "$my_app"`, `$my_app`},
		{"pipeline assign does not leak", `my_app=/tmp/local | echo "$my_app"`, `$my_app`},
	}

	for _, tc := range mustRefuse {
		t.Run("refuse/"+tc.name, func(t *testing.T) {
			name, ref, found := commandsurface.FindExpandedRetiredVariable(t.Context(), tc.source, retired)
			if !found || name != "my_app" {
				t.Fatalf("FindExpandedRetiredVariable(%q) = (%q, %q, %v); want (my_app, %q, true)", tc.source, name, ref, found, tc.wantRef)
			}
			if ref != tc.wantRef {
				t.Fatalf("ref = %q want %q", ref, tc.wantRef)
			}
		})
	}

	mustAllow := []struct {
		name   string
		source string
	}{
		{"single quoted", `echo '$my_app/config.json'`},
		{"escaped dollar", `echo "\$my_app/config.json"`},
		{"single quoted heredoc", "cat <<'EOF'\n$my_app/config.json\nEOF\n"},
		{"double quoted heredoc", "cat <<\"EOF\"\n$my_app/config.json\nEOF\n"},
		{"other active variable", `cat "$my_app_2/config.json"`},
		{"assigned before semi", `my_app=/tmp/local; echo "$my_app"`},
		{"assigned before and", `my_app=/tmp/local && echo "$my_app"`},
		{"exported before", `export my_app=/tmp/local; echo "$my_app"`},
		{"for loop var", `for my_app in a b; do echo "$my_app"; done`},
		{"read before", `read my_app; echo "$my_app"`},
		{"unset before", `unset my_app; echo "$my_app"`},
	}

	for _, tc := range mustAllow {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			name, ref, found := commandsurface.FindExpandedRetiredVariable(t.Context(), tc.source, retired)
			if found {
				t.Fatalf("FindExpandedRetiredVariable(%q) unexpectedly matched (%q, %q)", tc.source, name, ref)
			}
		})
	}
}
