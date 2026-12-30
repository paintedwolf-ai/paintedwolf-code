package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

func TestParseComments(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		file string
		src  string
		want string
	}{
		{name: "go", file: "fixture.go", src: "package fixture\n// explain the branch\nvar value = 1\n", want: "// explain the branch"},
		{name: "typescript", file: "fixture.ts", src: "const value = 1; // preserve ordering\n", want: "// preserve ordering"},
		{name: "python", file: "fixture.py", src: "value = 1  # preserve ordering\n", want: "# preserve ordering"},
		{name: "diff", file: "fixture.patch", src: "# patch note\n+# added\n-# removed\n # context\n", want: "# patch note"},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			grammar := grammars.DetectLanguage(test.file)
			if grammar == nil || grammar.Language == nil {
				t.Fatalf("no grammar for %s", test.file)
			}
			language := grammar.Language()
			parser := gotreesitter.NewParser(language)
			comments, timedOut, err := extractComments(syntaxParser{language: language, parser: parser}, grammar.Name, []byte(test.src), time.Second)
			if err != nil {
				t.Fatalf("extract comments: %v", err)
			}
			if timedOut {
				t.Fatal("extract comments timed out")
			}
			if len(comments) != 1 || comments[0].Text != test.want {
				t.Fatalf("comments = %#v, want %q", comments, test.want)
			}
		})
	}
}

func TestInspect(t *testing.T) {
	t.Parallel()
	opts := options{
		maxLineLength:           20,
		workMarkersRequireIssue: true,
		issuePattern:            regexp.MustCompile(`#[0-9]+`),
		localHomePath:           regexp.MustCompile(`/Users/example`),
		forbidden:               []namedPattern{{name: "internal-name", pattern: regexp.MustCompile(`secret-name`)}},
	}
	item := comment{Language: "go", Kind: "comment", StartRow: 3, StartCol: 1, Text: "// HACK explain /Users/example secret-name beyond the limit"}
	findings := inspect("fixture.go", item, opts)
	if len(findings) != 4 {
		t.Fatalf("got %d findings, want 4: %#v", len(findings), findings)
	}
	item.Text += " commentlint:allow work-marker"
	findings = inspect("fixture.go", item, opts)
	for _, finding := range findings {
		if finding.Rule == "work-marker" {
			t.Fatal("work marker suppression was ignored")
		}
	}
}

func TestWorkMarkersAreExplicit(t *testing.T) {
	t.Parallel()
	if workMarkerPattern.MatchString("PHP and Hack") {
		t.Fatal("ordinary title case text matched")
	}
	if !workMarkerPattern.MatchString("// HACK #123") {
		t.Fatal("uppercase marker was missed")
	}
}

func TestLexicalComments(t *testing.T) {
	t.Parallel()
	src := "const url = 'https://example.com/a/long/path'; // line\n/* block\ncomment */\n"
	comments, supported := lexicalComments("typescript", []byte(src))
	if !supported {
		t.Fatal("typescript lexer is unavailable")
	}
	if len(comments) != 2 {
		t.Fatalf("comments = %#v", comments)
	}
	if comments[0].Text != "// line" || comments[0].StartRow != 1 || comments[0].StartCol != 48 {
		t.Fatalf("line comment = %#v", comments[0])
	}
	if comments[1].Text != "/* block\ncomment */" || comments[1].StartRow != 2 {
		t.Fatalf("block comment = %#v", comments[1])
	}
}

func TestCommentlessGrammarHasNoComments(t *testing.T) {
	t.Parallel()
	comments, supported := lexicalComments("json", []byte(`{"note":"TODO /Users/example"}`))
	if !supported || len(comments) != 0 {
		t.Fatalf("comments = %#v", comments)
	}
}

func TestHashCommentAfterCode(t *testing.T) {
	t.Parallel()
	comments, supported := lexicalComments("python", []byte("value = 1# HACK\n"))
	if !supported {
		t.Fatal("python lexer is unavailable")
	}
	if len(comments) != 1 || comments[0].Text != "# HACK" {
		t.Fatalf("comments = %#v", comments)
	}
}

func TestNestedBlockComment(t *testing.T) {
	t.Parallel()
	comments, supported := lexicalComments("rust", []byte("/* outer /* inner */ HACK */\n"))
	if !supported || len(comments) != 1 || comments[0].Text != "/* outer /* inner */ HACK */" {
		t.Fatalf("comments = %#v", comments)
	}
}

func TestUnknownLanguageRequiresSyntaxValidation(t *testing.T) {
	t.Parallel()
	comments, supported := lexicalComments("some_unknown_lang", []byte("// HACK\n"))
	if supported || len(comments) != 0 {
		t.Fatalf("comments = %#v, supported = %v", comments, supported)
	}
}

func TestPotentialFindingUsesSyntaxValidation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	opts := options{
		root: root, maxLineLength: 120, workMarkersRequireIssue: true,
		issuePattern: regexp.MustCompile(`#[0-9]+`), parseTimeout: time.Second,
	}
	languages := languageRegistry{values: map[string]*gotreesitter.Language{}}
	tests := []struct {
		name         string
		source       string
		wantFindings int
	}{
		{name: "template text", source: "const value = `// HACK`;\n"},
		{name: "comment", source: "const value = 1; // HACK\n", wantFindings: 1},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(root, test.name+".ts")
			if err := os.WriteFile(path, []byte(test.source), 0o600); err != nil {
				t.Fatalf("write fixture: %v", err)
			}
			result := scanFile(opts, fileJob{path: path, rel: filepath.Base(path)}, map[string]syntaxParser{}, &languages)
			if result.err != nil {
				t.Fatalf("scan file: %v", result.err)
			}
			if !result.validated {
				t.Fatal("potential finding was not syntax-validated")
			}
			if len(result.findings) != test.wantFindings {
				t.Fatalf("findings = %#v", result.findings)
			}
		})
	}
}

func TestLoadConfig(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	data := `{"max_line_length":88,"work_markers_require_issue":false,"excludes":["generated"]}`
	if err := os.WriteFile(filepath.Join(root, "commentlint.json"), []byte(data), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := loadConfig(root, "commentlint.json")
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.MaxLineLength == nil || *cfg.MaxLineLength != 88 {
		t.Fatalf("max line length = %v", cfg.MaxLineLength)
	}
	if cfg.WorkMarkersRequireIssue == nil || *cfg.WorkMarkersRequireIssue {
		t.Fatalf("work markers require issue = %v", cfg.WorkMarkersRequireIssue)
	}
	if len(cfg.Excludes) != 1 || cfg.Excludes[0] != "generated" {
		t.Fatalf("excludes = %#v", cfg.Excludes)
	}
}

func TestCompileForbiddenRejectsDuplicateNames(t *testing.T) {
	t.Parallel()
	if _, err := compileForbidden([]string{"name=one", "name=two"}); err == nil {
		t.Fatal("duplicate rule was accepted")
	}
}

func TestDiffCommentsExcludeChangedAndContextLines(t *testing.T) {
	src := "# patch note\n+# added source\n-# deleted source\n # context\n@@ -1 +1 @@\n"
	comments, supported := lexicalComments("diff", []byte(src))
	if !supported || len(comments) != 1 || comments[0].Text != "# patch note" || comments[0].StartRow != 1 {
		t.Fatalf("diff comments = %#v, supported = %v", comments, supported)
	}
}

func TestRegexQuoteBeforeLineCommentUsesSyntaxValidation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	opts := options{
		root: root, maxLineLength: 120, workMarkersRequireIssue: true,
		issuePattern: regexp.MustCompile(`#[0-9]+`), parseTimeout: time.Second,
	}
	languages := languageRegistry{values: map[string]*gotreesitter.Language{}}

	regexWithComment := "const quote = /\"/; // TODO missing issue \"\n"
	if _, supported := lexicalComments("typescript", []byte(regexWithComment)); supported {
		t.Fatal("regex literal containing quote before comment must fall back to syntax validation")
	}

	tests := []struct {
		name         string
		source       string
		wantFindings int
	}{
		{name: "regex-quote-comment", source: regexWithComment, wantFindings: 1},
		{name: "string-with-todo", source: "const text = \"// TODO inside string\";\n", wantFindings: 0},
		{name: "division-then-string-with-todo", source: "const ratio = a / b; const text = \"// TODO inside string\";\n", wantFindings: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(root, tc.name+".ts")
			if err := os.WriteFile(path, []byte(tc.source), 0o600); err != nil {
				t.Fatalf("write fixture: %v", err)
			}
			result := scanFile(opts, fileJob{path: path, rel: filepath.Base(path)}, map[string]syntaxParser{}, &languages)
			if result.err != nil {
				t.Fatalf("scan file: %v", result.err)
			}
			if len(result.findings) != tc.wantFindings {
				t.Fatalf("findings = %#v, want %d", result.findings, tc.wantFindings)
			}
		})
	}
}

func TestLargeDiffReportsCommentsWithoutSyntaxParsing(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "large.patch")
	src := "# TODO patch note\n" + strings.Repeat("@@ -1 +1 @@\n-# old\n+# new\n", 10000)
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write diff: %v", err)
	}
	opts := options{root: root, maxLineLength: 120, workMarkersRequireIssue: true,
		issuePattern: regexp.MustCompile(`#[0-9]+`), parseTimeout: time.Nanosecond}
	result := scanFile(opts, fileJob{path: path, rel: "large.patch"}, map[string]syntaxParser{},
		&languageRegistry{values: map[string]*gotreesitter.Language{}})
	if result.err != nil || result.timedOut || result.validated || len(result.findings) != 1 {
		t.Fatalf("diff scan = %+v", result)
	}
}

func TestMountIntakeHeaderComments(t *testing.T) {
	path := filepath.Join("..", "..", "packaging", "linux", "mount-intake", "syscall.h")
	result := scanFile(options{maxLineLength: 120, parseTimeout: 30 * time.Second},
		fileJob{path: path, rel: "packaging/linux/mount-intake/syscall.h"},
		map[string]syntaxParser{}, &languageRegistry{values: map[string]*gotreesitter.Language{}})
	if result.err != nil || result.timedOut || !result.scanned || result.comments != 1 || len(result.findings) != 0 {
		t.Fatalf("scan actual GNU assembly header: %+v", result)
	}
}

func TestCCommentsRespectAssemblyStrings(t *testing.T) {
	source := `__asm__ volatile("/* literal */ // literal");
char *escaped = "escaped\" // literal"; // actual
char marker = '/';
/* block */
`
	comments, supported := lexicalComments("c", []byte(source))
	if !supported || len(comments) != 2 || comments[0].Text != "// actual" || comments[1].Text != "/* block */" {
		t.Fatalf("C comments outside assembly and character strings: supported=%t comments=%+v", supported, comments)
	}
	if comments[0].StartRow != 2 || comments[1].StartRow != 4 {
		t.Fatalf("C comment source rows: %+v", comments)
	}
}

func TestCIncompleteAndLogicalLineSyntaxRequiresParser(t *testing.T) {
	cases := []string{`"unterminated`, `'unterminated`, `/* unterminated`, `"escaped\"`, `"dangling\`, "\"line\rbreak\"", `1'000 // digit separator`}
	for _, newline := range []string{"\n", "\r\n", "\r"} {
		cases = append(cases, "// comment "+"\\"+newline+"continued"+newline, "/"+"\\"+newline+"* hidden block */")
	}
	for _, trigraph := range []string{"??=", "??/", "??'", "??(", "??)", "??!", "??<", "??>", "??-"} {
		cases = append(cases, trigraph, `"escaped`+trigraph+`" // hidden`)
	}
	for _, source := range cases {
		if comments, supported := lexicalComments("c", []byte(source)); supported || comments != nil {
			t.Fatalf("C incomplete or logical-line syntax accepted by physical-line lexer: %q %+v", source, comments)
		}
	}
}

func TestCCommentFindingsStillValidateSyntax(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fixture.c")
	if err := os.WriteFile(path, []byte("/* this comment exceeds the limit */\nint value;\n"), 0o600); err != nil {
		t.Fatalf("write C comment fixture: %v", err)
	}
	result := scanFile(options{maxLineLength: 10, parseTimeout: 30 * time.Second},
		fileJob{path: path, rel: "fixture.c"}, map[string]syntaxParser{}, &languageRegistry{values: map[string]*gotreesitter.Language{}})
	if result.err != nil || result.timedOut || !result.validated || len(result.findings) != 1 || result.findings[0].Rule != "line-length" {
		t.Fatalf("C potential finding lost syntax validation: %+v", result)
	}
}

func TestRustLifetimesAndCharLiteralsValidateTrailingComments(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		source        string
		wantValidated bool
		wantRule      string
		wantLine      int
		wantCol       int
	}{
		{
			name:          "lifetime followed by trailing work marker",
			source:        "fn borrow<'a>(x: &str) -> &str { x } // TODO missing issue\n",
			wantValidated: true,
			wantRule:      "work-marker",
			wantLine:      1,
			wantCol:       38,
		},
		{
			name:          "lifetimes surrounding block work marker",
			source:        "fn pair<'a>(/* TODO missing issue */ x: &'a str) -> &'a str { x }\n",
			wantValidated: true,
			wantRule:      "work-marker",
			wantLine:      1,
			wantCol:       13,
		},
		{
			name:          "lifetime with marker only inside string literal",
			source:        "fn borrow<'a>(x: &'a str) -> &'static str { \"// TODO inside string\" }\n",
			wantValidated: true,
		},
		{
			name:          "lifetime with valid issue exception",
			source:        "fn borrow<'a>(x: &str) -> &str { x } // TODO #123\n",
			wantValidated: true,
		},
		{
			name:          "char literal followed by trailing work marker",
			source:        "const SLASH: char = '/'; // TODO missing issue\n",
			wantValidated: true,
			wantRule:      "work-marker",
			wantLine:      1,
			wantCol:       26,
		},
		{
			name:          "escaped char literal with marker only inside string literal",
			source:        "const QUOTE: char = '\\''; const S: &str = \"// TODO inside string\";\n",
			wantValidated: false,
		},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			rel := "fixture.rs"
			path := filepath.Join(dir, rel)
			if err := os.WriteFile(path, []byte(tc.source), 0o600); err != nil {
				t.Fatalf("write rust fixture: %v", err)
			}
			opts := options{
				root: dir, maxLineLength: 120, workMarkersRequireIssue: true,
				issuePattern: regexp.MustCompile(`#[0-9]+`), parseTimeout: 10 * time.Second,
			}
			result := scanFile(opts, fileJob{path: path, rel: rel}, map[string]syntaxParser{}, &languageRegistry{values: map[string]*gotreesitter.Language{}})
			if result.err != nil || result.timedOut {
				t.Fatalf("scan rust fixture: %+v", result)
			}
			if result.validated != tc.wantValidated {
				t.Fatalf("validated = %t, want %t (result=%+v)", result.validated, tc.wantValidated, result)
			}
			if tc.wantRule == "" {
				if len(result.findings) != 0 {
					t.Fatalf("unexpected findings: %+v", result.findings)
				}
				return
			}
			if len(result.findings) != 1 {
				t.Fatalf("got %d findings, want 1: %+v", len(result.findings), result.findings)
			}
			got := result.findings[0]
			if got.Path != rel || got.Line != tc.wantLine || got.Column != tc.wantCol || got.Rule != tc.wantRule {
				t.Fatalf("finding = %+v, want path=%q line=%d col=%d rule=%q", got, rel, tc.wantLine, tc.wantCol, tc.wantRule)
			}
		})
	}
}

func TestJSTemplateApostropheValidatesTrailingComments(t *testing.T) {
	t.Parallel()
	exts := []string{".js", ".ts", ".tsx"}
	tests := []struct {
		name          string
		source        string
		wantValidated bool
		wantRule      string
		wantLine      int
		wantCol       int
	}{
		{
			name:          "template apostrophe followed by trailing work marker",
			source:        "const msg = `don't skip`; // TODO missing issue\n",
			wantValidated: true,
			wantRule:      "work-marker",
			wantLine:      1,
			wantCol:       27,
		},
		{
			name:          "template apostrophe with paired quote after block marker",
			source:        "const a = `don't`; /* TODO missing issue */ const b = 'ok';\n",
			wantValidated: true,
			wantRule:      "work-marker",
			wantLine:      1,
			wantCol:       20,
		},
		{
			name:          "template apostrophe with marker only inside literal",
			source:        "const msg = `don't // TODO inside template`;\n",
			wantValidated: true,
		},
		{
			name:          "template apostrophe with valid issue exception",
			source:        "const msg = `don't skip`; // TODO #123\n",
			wantValidated: true,
		},
		{
			name:          "plain template literal without quotes stays lexical",
			source:        "const msg = `plain template`; // ordinary note\n",
			wantValidated: false,
		},
	}
	for _, ext := range exts {
		ext := ext
		for _, tc := range tests {
			tc := tc
			t.Run(ext+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				rel := "fixture" + ext
				path := filepath.Join(dir, rel)
				if err := os.WriteFile(path, []byte(tc.source), 0o600); err != nil {
					t.Fatalf("write %s fixture: %v", ext, err)
				}
				opts := options{
					root: dir, maxLineLength: 120, workMarkersRequireIssue: true,
					issuePattern: regexp.MustCompile(`#[0-9]+`), parseTimeout: 10 * time.Second,
				}
				result := scanFile(opts, fileJob{path: path, rel: rel}, map[string]syntaxParser{}, &languageRegistry{values: map[string]*gotreesitter.Language{}})
				if result.err != nil || result.timedOut {
					t.Fatalf("scan %s fixture: %+v", ext, result)
				}
				if result.validated != tc.wantValidated {
					t.Fatalf("validated = %t, want %t (result=%+v)", result.validated, tc.wantValidated, result)
				}
				if tc.wantRule == "" {
					if len(result.findings) != 0 {
						t.Fatalf("unexpected findings: %+v", result.findings)
					}
					return
				}
				if len(result.findings) != 1 {
					t.Fatalf("got %d findings, want 1: %+v", len(result.findings), result.findings)
				}
				got := result.findings[0]
				if got.Path != rel || got.Line != tc.wantLine || got.Column != tc.wantCol || got.Rule != tc.wantRule {
					t.Fatalf("finding = %+v, want path=%q line=%d col=%d rule=%q", got, rel, tc.wantLine, tc.wantCol, tc.wantRule)
				}
			})
		}
	}
}

func TestManyPlainLiteralsBeforeFinalAmbiguousMarker(t *testing.T) {
	t.Parallel()
	const plainCount = 2000
	tests := []struct {
		name      string
		file      string
		prefix    string
		finalLine string
		wantCol   int
	}{
		{
			name:      "rust char literals before lifetime and trailing marker",
			file:      "many.rs",
			prefix:    strings.Repeat("const C: char = 'x';\n", plainCount),
			finalLine: "fn borrow<'a>(x: &str) -> &str { x } // TODO missing issue\n",
			wantCol:   38,
		},
		{
			name:      "ts plain templates before apostrophe template and trailing marker",
			file:      "many.ts",
			prefix:    strings.Repeat("const v = `plain`;\n", plainCount),
			finalLine: "const msg = `don't skip`; // TODO missing issue\n",
			wantCol:   27,
		},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, tc.file)
			if err := os.WriteFile(path, []byte(tc.prefix+tc.finalLine), 0o600); err != nil {
				t.Fatalf("write fixture: %v", err)
			}
			opts := options{
				root: dir, maxLineLength: 120, workMarkersRequireIssue: true,
				issuePattern: regexp.MustCompile(`#[0-9]+`), parseTimeout: 10 * time.Second,
			}
			result := scanFile(opts, fileJob{path: path, rel: tc.file}, map[string]syntaxParser{}, &languageRegistry{values: map[string]*gotreesitter.Language{}})
			if result.err != nil || result.timedOut || !result.validated {
				t.Fatalf("scan %s: %+v", tc.file, result)
			}
			if len(result.findings) != 1 {
				t.Fatalf("got %d findings, want 1: %+v", len(result.findings), result.findings)
			}
			got := result.findings[0]
			wantLine := plainCount + 1
			if got.Path != tc.file || got.Line != wantLine || got.Column != tc.wantCol || got.Rule != "work-marker" {
				t.Fatalf("finding = %+v, want path=%q line=%d col=%d rule=%q", got, tc.file, wantLine, tc.wantCol, "work-marker")
			}
		})
	}
}
