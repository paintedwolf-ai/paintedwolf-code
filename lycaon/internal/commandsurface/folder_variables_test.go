package commandsurface

import (
	"strings"
	"testing"
)

func TestResolveFolderVariables(t *testing.T) {
	t.Parallel()
	vars := map[string]string{
		"api":          "/work/payments-api",
		"scratch":      "/state/scratch/s1",
		"grafana_dash": "/work/Client Work/Grafana Dash",
	}

	for _, tc := range folderResolutionCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, changed := ResolveFolderVariables(t.Context(), tc.source, vars)
			if changed != tc.wantChanged {
				t.Fatalf("changed = %v, want %v (got %q)", changed, tc.wantChanged, got)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

var folderResolutionCases = []struct {
	name        string
	source      string
	want        string
	wantChanged bool
}{
	{
		name:        "rm scratch tmp",
		source:      `rm -rf "$scratch/tmp"`,
		want:        `rm -rf "/state/scratch/s1/tmp"`,
		wantChanged: true,
	},
	{
		name:        "rm api build",
		source:      `rm -rf "$api/build"`,
		want:        `rm -rf "/work/payments-api/build"`,
		wantChanged: true,
	},
	{
		name:        "chmod api file",
		source:      `chmod 600 "$api/x"`,
		want:        `chmod 600 "/work/payments-api/x"`,
		wantChanged: true,
	},
	{
		name:        "git -C api clean",
		source:      `git -C "$api" clean -fd`,
		want:        `git -C "/work/payments-api" clean -fd`,
		wantChanged: true,
	},
	{
		name:        "compound command preserves structure",
		source:      `cd "$api" && rm -rf "$api/build"`,
		want:        `cd "/work/payments-api" && rm -rf "/work/payments-api/build"`,
		wantChanged: true,
	},
	{
		name:        "double-quoted path with spaces",
		source:      `cat "$grafana_dash/My Dashboard.json"`,
		want:        `cat "/work/Client Work/Grafana Dash/My Dashboard.json"`,
		wantChanged: true,
	},
	{
		name:        "unquoted path with spaces left for Bash field splitting",
		source:      `echo $grafana_dash/x`,
		want:        `echo $grafana_dash/x`,
		wantChanged: false,
	},
	{
		name:        "unquoted safe path resolves",
		source:      `rm -rf $api/build`,
		want:        `rm -rf /work/payments-api/build`,
		wantChanged: true,
	},
	{
		name:        "assignment blocks resolution of written var",
		source:      `api=/; rm -rf "$api/build"`,
		want:        `api=/; rm -rf "$api/build"`,
		wantChanged: false,
	},
	{
		name:        "eval blocks all resolution",
		source:      `eval 'api=/'; rm -rf "$api/build"`,
		want:        `eval 'api=/'; rm -rf "$api/build"`,
		wantChanged: false,
	},
	{
		name:        "source blocks all resolution",
		source:      `source ./env.sh; rm -rf "$api/build"`,
		want:        `source ./env.sh; rm -rf "$api/build"`,
		wantChanged: false,
	},
	{
		name:        "read blocks written var",
		source:      `read api; rm -rf "$api/build"`,
		want:        `read api; rm -rf "$api/build"`,
		wantChanged: false,
	},
	{
		name:        "for loop blocks loop var",
		source:      `for api in /; do rm -rf "$api/build"; done`,
		want:        `for api in /; do rm -rf "$api/build"; done`,
		wantChanged: false,
	},
	{
		name:        "export blocks exported var",
		source:      `export api; echo "$api"`,
		want:        `export api; echo "$api"`,
		wantChanged: false,
	},
	{
		name:        "unset blocks unset var",
		source:      `unset api; rm -rf "$api/build"`,
		want:        `unset api; rm -rf "$api/build"`,
		wantChanged: false,
	},
	{
		name:        "declare blocks declared var",
		source:      `declare api=/; rm -rf "$api/build"`,
		want:        `declare api=/; rm -rf "$api/build"`,
		wantChanged: false,
	},
	{
		name:        "writing one var still allows resolving another",
		source:      `api=/; rm -rf "$scratch/tmp"`,
		want:        `api=/; rm -rf "/state/scratch/s1/tmp"`,
		wantChanged: true,
	},
	{
		name:        "single quotes untouched",
		source:      `echo '$api'`,
		want:        `echo '$api'`,
		wantChanged: false,
	},
	{
		name:        "parameter operator untouched",
		source:      `echo "${api%/}"`,
		want:        `echo "${api%/}"`,
		wantChanged: false,
	},
	{
		name:        "braced simple parameter resolves",
		source:      `echo "${api}/x"`,
		want:        `echo "/work/payments-api/x"`,
		wantChanged: true,
	},
	{
		name:        "dynamic command word blocks resolution",
		source:      `"$cmd" api=/; rm -rf "$api/build"`,
		want:        `"$cmd" api=/; rm -rf "$api/build"`,
		wantChanged: false,
	},
	{
		name:        "builtin read blocks resolution",
		source:      `builtin read api; rm -rf "$api/build"`,
		want:        `builtin read api; rm -rf "$api/build"`,
		wantChanged: false,
	},
	{
		name:        "escaped trap text stays whole",
		source:      `trap "rm -r /etc \"\$api\"" EXIT; ls "$api"`,
		want:        `trap "rm -r /etc \"\$api\"" EXIT; ls "/work/payments-api"`,
		wantChanged: true,
	},
	{
		name:        "arithmetic assignment blocks resolution",
		source:      `(( api = 1 )); ls "$api"`,
		want:        `(( api = 1 )); ls "$api"`,
		wantChanged: false,
	},
	{
		name:        "changed IFS blocks unquoted expansion",
		source:      `IFS=/; echo $api`,
		want:        `IFS=/; echo $api`,
		wantChanged: false,
	},
	{
		name:        "changed IFS still allows double-quoted expansion",
		source:      `IFS=/; rm -rf "$api/build"`,
		want:        `IFS=/; rm -rf "/work/payments-api/build"`,
		wantChanged: true,
	},
}

func TestFolderVariablePathsInCompoundPrograms(t *testing.T) {
	t.Parallel()
	vars := map[string]string{"folder": "/work/demo"}
	for _, program := range []string{
		`if [[ -d "$folder" ]]; then ls "$folder"; else echo "$folder"; fi`,
		`while [[ -d "$folder" ]]; do ls "$folder"; done`,
		`for entry in "$folder"; do ls "$folder"; done`,
		`case "$folder" in "$folder") ls "$folder";; esac`,
		`(cd "$folder" && ls "$folder")`,
		`list() { ls "$folder"; }`,
		`echo "$(ls "$folder")"`,
		`ls < "$folder/files"`,
		`export other="$folder"`,
		`rm -r {$folder,/etc}`,
		`rm -r {"$folder"/a,b}/{c,$folder}`,
		"cat <<END\n$folder/files\nEND",
		`paths=("$folder" /etc); ls "${paths[@]}"`,
		`ls "${other:-$folder}"`,
		`trap 'rm -r "$folder"' EXIT`,
	} {
		got, changed := ResolveFolderVariables(t.Context(), program, vars)
		want := strings.ReplaceAll(program, "$folder", vars["folder"])
		if !changed || got != want {
			t.Errorf("resolve(%q) = %q, %v; want %q, true", program, got, changed, want)
		}
		name, ref, found := FindExpandedRetiredVariable(t.Context(), program, map[string]struct{}{"folder": {}})
		if !found || name != "folder" || ref != "$folder" {
			t.Errorf("retired lookup in %q = %q, %q, %v", program, name, ref, found)
		}
	}
}
