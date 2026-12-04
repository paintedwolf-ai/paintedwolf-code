package toolreach

import (
	"path/filepath"
	"testing"
)

func TestQuoteProgramKeepsSessionAddressesResolvable(t *testing.T) {
	for _, tc := range []struct {
		words []string
		want  string
	}{
		{[]string{"sed", "-n", "251,400p", "@output/prog.stdout"}, `sed -n 251,400p "$output/prog.stdout"`},
		{[]string{"sed", "-n", "251,400p", "$output/prog.stdout"}, `sed -n 251,400p "$output/prog.stdout"`},
		{[]string{"@output/my file's.stdout"}, `"$output/my file's.stdout"`},
		{[]string{"$output/my file's.stdout"}, `"$output/my file's.stdout"`},
		{[]string{"@Output"}, `"$output"`},
		{[]string{"$scratch"}, `"$scratch"`},
		{[]string{`@scratch/my $file "q" \ ` + "`cmd`"}, `"$scratch/my \$file \"q\" \\ ` + "\\`cmd\\`\""},
		{[]string{"@not-a-label/x"}, "'@not-a-label/x'"},
		{[]string{"a b"}, "'a b'"},
		{[]string{"/outside/plain.txt"}, "'/outside/plain.txt'"},
		{[]string{"/outside/my file's.txt"}, `'/outside/my file'\''s.txt'`},
		{[]string{"code-rewrite", "--pattern", "$A", "--rewrite", "$B"}, `code-rewrite --pattern '$A' --rewrite '$B'`},
	} {
		if got := QuoteProgram(tc.words); got != tc.want {
			t.Errorf("QuoteProgram(%q) = %q, want %q", tc.words, got, tc.want)
		}
	}
}

func TestQuoteProgramWithFoldersRewritesAndEscapes(t *testing.T) {
	scratch := t.TempDir()
	api := t.TempDir()
	outside := t.TempDir()
	folders := map[string]string{
		"scratch": scratch,
		"api":     api,
	}
	tricky := `dir with space/$var "q" \ ` + "`tick`" + `.txt`
	words := []string{
		"ls", "-ld",
		filepath.Join(scratch, tricky),
		filepath.Join(api, "sub", "my $file.txt"),
		filepath.Join(outside, "other.txt"),
	}
	got := QuoteProgramWithFolders(words, folders)
	want := `ls -ld "$scratch/dir with space/\$var \"q\" \\ ` + "\\`tick\\`" + `.txt" "$api/sub/my \$file.txt" '` + filepath.Join(outside, "other.txt") + `'`
	if got != want {
		t.Fatalf("QuoteProgramWithFolders() =\n  %s\nwant:\n  %s", got, want)
	}
}
