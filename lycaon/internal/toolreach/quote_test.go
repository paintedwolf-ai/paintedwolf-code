package toolreach

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/commandmode"
)

func TestQuoteProgramKeepsLiteralArgumentsUnchanged(t *testing.T) {
	for _, tc := range []struct {
		words []string
		want  string
	}{
		{[]string{"printf", "%s", "@output/prog.stdout"}, `printf %s '@output/prog.stdout'`},
		{[]string{"printf", "%s", "$output/prog.stdout"}, `printf %s '$output/prog.stdout'`},
		{[]string{"printf", "%s", "$scratch"}, `printf %s '$scratch'`},
		{[]string{"printf", "%s", "/work/api/file.txt"}, `printf %s /work/api/file.txt`},
		{[]string{"@not-a-label/x"}, "'@not-a-label/x'"},
		{[]string{"a b"}, "'a b'"},
		{[]string{"code-rewrite", "--pattern", "$A", "--rewrite", "$B"}, `code-rewrite --pattern '$A' --rewrite '$B'`},
	} {
		if got := QuoteProgram(tc.words); got != tc.want {
			t.Errorf("QuoteProgram(%q) = %q, want %q", tc.words, got, tc.want)
		}
	}
}

func TestQuotedProgramSplitsBackIntoItsWords(t *testing.T) {
	for _, words := range [][]string{
		{"sqlite3", "-readonly", "$db/records.db", "SELECT 1 FROM t WHERE id = 'a b' AND n > 1; SELECT 2"},
		{"printf", "%s", `it's "quoted" and \ escaped`, "'", `\`, "", "a\tb"},
	} {
		quoted := QuoteProgram(words)
		if got := commandmode.Words(quoted); !slices.Equal(got, words) {
			t.Errorf("Words(%s) = %q, want %q", quoted, got, words)
		}
	}
	path := `$scratch/my $file "q" \ it's`
	if got := commandmode.Words("cat " + QuotePath(path, nil)); !slices.Equal(got, []string{"cat", path}) {
		t.Errorf("a quoted path splits into %q, want %q", got, path)
	}
}

func TestQuotePathHandlesSessionAndFolderPaths(t *testing.T) {
	for _, tc := range []struct {
		path string
		want string
	}{
		{"@output/prog.stdout", `"$output/prog.stdout"`},
		{"$output/prog.stdout", `"$output/prog.stdout"`},
		{"@output/my file's.stdout", `"$output/my file's.stdout"`},
		{"$output/my file's.stdout", `"$output/my file's.stdout"`},
		{"@Output", `"$output"`},
		{"@Output/", `"$output/"`},
		{"$scratch", `"$scratch"`},
		{"$scratch/sub/", `"$scratch/sub/"`},
		{`@scratch/my $file "q" \ ` + "`cmd`", `"$scratch/my \$file \"q\" \\ ` + "\\`cmd\\`\""},
		{"/outside/plain.txt", "'/outside/plain.txt'"},
		{"/outside/my file's.txt", `'/outside/my file'\''s.txt'`},
	} {
		if got := QuotePath(tc.path, nil); got != tc.want {
			t.Errorf("QuotePath(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestQuoteProgramPathsPreservesSymlinksTrailingSlashSiblingsNestedAndMissing(t *testing.T) {
	base := t.TempDir()
	apiDir := filepath.Join(base, "api")
	api2Dir := filepath.Join(base, "api2")
	nestedDir := filepath.Join(apiDir, "sub")
	outsideDir := t.TempDir()
	for _, dir := range []string{apiDir, api2Dir, nestedDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	targetFile := filepath.Join(apiDir, "real.txt")
	if err := os.WriteFile(targetFile, []byte("real"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	// Symlink inside api pointing to another file inside api, and one pointing outside.
	inLink := filepath.Join(apiDir, "in-link")
	if err := os.Symlink(targetFile, inLink); err != nil {
		t.Fatalf("symlink in-link: %v", err)
	}
	outTarget := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outTarget, []byte("out"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	outLink := filepath.Join(apiDir, "out-link")
	if err := os.Symlink(outTarget, outLink); err != nil {
		t.Fatalf("symlink out-link: %v", err)
	}

	folders := map[string]string{
		"ws":      base,
		"api":     apiDir,
		"api2":    api2Dir,
		"api_sub": nestedDir,
	}

	cases := []struct {
		name string
		path string
		want string
	}{
		{"symlink to sibling preserves entry", inLink, `"$api/in-link"`},
		{"symlink to outside preserves entry", outLink, `"$api/out-link"`},
		{"uncollapsed dotdot across symlink preserved verbatim", apiDir + "/link/../x", `"$api/link/../x"`},
		{"terminal slash-dot on root preserved verbatim", apiDir + "/.", `"$api/."`},
		{"terminal slash-dot on child preserved verbatim", apiDir + "/dir/.", `"$api/dir/."`},
		{"escaping dotdot falls back to parent or quoted abs", apiDir + "/../api2/file.txt", `"$ws/api/../api2/file.txt"`},
		{"escaping dotdot above all roots stays quoted abs", base + "/../outside.txt", "'" + base + "/../outside.txt'"},
		{"trailing slash on root", apiDir + "/", `"$api/"`},
		{"trailing slash on child dir", filepath.Join(apiDir, "dir") + "/", `"$api/dir/"`},
		{"sibling overlapping prefix", filepath.Join(api2Dir, "file.txt"), `"$api2/file.txt"`},
		{"nested deepest root wins", filepath.Join(nestedDir, "deep.go"), `"$api_sub/deep.go"`},
		{"missing final entry", filepath.Join(apiDir, "does", "not", "exist.txt"), `"$api/does/not/exist.txt"`},
		{"outside folder stays single-quoted abs", outTarget, "'" + outTarget + "'"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := QuotePath(tc.path, folders); got != tc.want {
				t.Fatalf("QuotePath(%q) = %q, want %q", tc.path, got, tc.want)
			}
		})
	}

	// Only known path operand indices are formatted; literal printf args survive unchanged.
	tricky := filepath.Join(apiDir, `dir space/$var "q" \ `+"`tick`"+`.txt`)
	got := QuoteProgramPaths([]string{"cat", tricky}, []int{1}, folders)
	want := `cat "$api/dir space/\$var \"q\" \\ ` + "\\`tick\\`" + `.txt"`
	if got != want {
		t.Fatalf("QuoteProgramPaths(cat) =\n  %s\nwant:\n  %s", got, want)
	}

	literalPrintf := QuoteProgramPaths([]string{"printf", "%s %s", tricky, "$output/prog.stdout"}, nil, folders)
	wantPrintf := `printf '%s %s' '` + tricky + `' '$output/prog.stdout'`
	if literalPrintf != wantPrintf {
		t.Fatalf("QuoteProgramPaths(printf) =\n  %s\nwant:\n  %s", literalPrintf, wantPrintf)
	}
}

func TestProgramCallShowsOnlyHostQuotedOperandsUnescaped(t *testing.T) {
	quoted := `"$db/my \$notes.db"`
	call, ok := ProgramCallWithOperands([]string{"sqlite3", quoted, "select '$x'"}, []int{1})
	want := QuoteProgram([]string{"sqlite3"}) + " " + quoted + " " + QuoteProgram([]string{"select '$x'"})
	if got := call.Args[ProgramTool]; !ok || got != want {
		t.Fatalf("call = %v, %t; want %q", got, ok, want)
	}
	for _, operand := range []string{
		`$db/notes.db`, `"/abs/notes.db"`, `"$db/$(id)"`, "\"$db/`id`\"", `"$db/a" "b"`, `"$db/a"; id`,
	} {
		if call, ok := ProgramCallWithOperands([]string{"sqlite3", operand}, []int{1}); ok {
			t.Errorf("operand %s was accepted as %v", operand, call.Args)
		}
	}
	for _, position := range []int{-1, 0, 2} {
		if _, ok := ProgramCallWithOperands([]string{quoted, quoted}, []int{position}); ok {
			t.Errorf("position %d was accepted", position)
		}
	}
}
