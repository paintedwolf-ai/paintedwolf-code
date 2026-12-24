package pathglob_test

import (
	"path/filepath"
	"regexp"
	"testing"

	"github.com/lycaon/lycaon/pkg/pathglob"
)

// One rule about files is asked three ways: about a whole path, about a path
// below a folder, and as an expression. Every pattern gets one answer.
func TestFileRuleHasOneAnswer(t *testing.T) {
	t.Parallel()
	const dir = "/home/pat/app"
	patterns := []string{
		"*", "**", "*.gen.ts", "**/*.gen.ts", "**/gen/*.ts", "**/gen/**", "/home/pat/app/gen/**", "/home/pat/app/*.ts",
		"/home/*/app/**/a.ts", "/home/pat/app", "/home/pat/other/**", "**/app/gen/*", "gen/**", "**/pat/**/b.gen.ts",
		"[ab].ts", "[!a].ts", "[^a-c].ts", "[+-9].ts", `[\]a].ts`, `[\-x].ts`, "?.ts", `\*.ts`, "a+b(1).ts", "é?.ts", "[é-ü].ts", "[a-cé].ts", "[!a]?.ts",
		"[a.ts", "a\\", "**/**/a.ts", "",
	}
	files := []string{
		"a.ts", "b.ts", "c.ts", "d.ts", "].ts", "-.ts", "x.ts", "*.ts", "3.ts", "éa.ts", "é.ts", "a+b(1).ts", "b.gen.ts", "gen", "gen/a.ts",
		"gen/b.gen.ts", "gen/deep/a.ts", "src/gen/a.ts", "src/b.gen.ts", "src/agen/a.ts", "app/gen/a", "b.gen.ts.map", "src/a.ts/x",
	}
	for _, pattern := range patterns {
		below := pathglob.Below(pattern, dir)
		for _, rel := range files {
			path := filepath.Join(dir, rel)
			want := pathglob.NamesFile(pattern, path)
			matched, expressed := false, false
			for _, rest := range below {
				matched = matched || pathglob.Match(rest, rel)
				if expression, err := pathglob.Expression(rest, dir); err == nil {
					expressed = expressed || regexp.MustCompile(expression).MatchString(path)
				}
			}
			if matched != want || expressed != want {
				t.Errorf("%q for %q: below %t, expression %t, want %t", pattern, path, matched, expressed, want)
			}
		}
	}
}

func TestExpressionRefusesWhatItCannotState(t *testing.T) {
	t.Parallel()
	for _, pattern := range []string{`[^\]].ts`, `[^\-].ts`, `[+-\]].ts`, "[^é].ts", "[é-漢].ts"} {
		if expression, err := pathglob.Expression(pattern, "/app"); err == nil {
			t.Errorf("%q became %q", pattern, expression)
		}
	}
}

func TestFoldersAreThoseAPatternSpellsOut(t *testing.T) {
	t.Parallel()
	for pattern, want := range map[string]string{
		"*.gen.ts": "", "**/*.gen.ts": "", "gen/**": "gen", "src/gen/*.ts": "src src/gen", "**/gen/*.ts": "**/gen",
	} {
		got := ""
		for i, folder := range pathglob.Folders(pattern) {
			if i > 0 {
				got += " "
			}
			got += folder
		}
		if got != want {
			t.Errorf("Folders(%q) = %q, want %q", pattern, got, want)
		}
	}
}
