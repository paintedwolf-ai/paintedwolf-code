package formatconfig

import (
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/editorconfig"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, body := range files {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(abs), 0o755))
		testutil.FailErr(t, "write "+rel, os.WriteFile(abs, []byte(body), 0o600))
	}
	return root
}

func resolveTool(t *testing.T, files map[string]string, rel string, id api.FormatTool) (Source, bool) {
	t.Helper()
	sources, err := Resolve(writeFiles(t, files), rel)
	testutil.FailErr(t, "resolve", err)
	for _, s := range sources {
		if s.Tool == id {
			return s, true
		}
	}
	return Source{}, false
}

func TestCatalogNamesEveryWireToolOnce(t *testing.T) {
	seen := map[api.FormatTool]bool{api.FormatToolEditorConfig: true}
	for _, tool := range catalog {
		if seen[tool.id] {
			t.Fatalf("%s is listed twice", tool.id)
		}
		seen[tool.id] = true
		if len(tool.files) == 0 || tool.settings == nil {
			t.Fatalf("%s has no files or settings reader", tool.id)
		}
	}
	for _, id := range api.AllFormatToolValues() {
		if !seen[id] {
			t.Fatalf("wire tool %s has no catalog entry", id)
		}
	}
	if len(seen) != len(api.AllFormatToolValues()) {
		t.Fatalf("catalog has %d tools, wire has %d", len(seen), len(api.AllFormatToolValues()))
	}
	names := ConfigNames()
	for _, n := range names {
		if strings.Contains(n, "/") {
			t.Fatalf("config name %q contains slash; want basename", n)
		}
	}
	for _, tool := range catalog {
		for _, f := range tool.files {
			base := path.Base(f.name)
			if !slices.Contains(names, base) {
				t.Fatalf("config names miss %s", base)
			}
		}
	}
	if len(names) != len(slices.Compact(slices.Sorted(slices.Values(names)))) {
		t.Fatalf("config names repeat: %v", names)
	}
}

func TestNearestConfigurationWins(t *testing.T) {
	got, ok := resolveTool(t, map[string]string{
		".prettierrc":          "printWidth: 120\n",
		"web/.prettierrc.json": `{"printWidth": 100, "useTabs": true}`,
	}, "web/src/app.ts", api.FormatToolPrettier)
	if !ok || got.Configs[0] != "web/.prettierrc.json" || got.Settings.LineWidth != 100 ||
		got.Settings.IndentStyle != editorconfig.IndentTab || got.Settings.IndentSize != 2 {
		t.Fatalf("prettier = %+v", got)
	}
}

func TestDocumentedDefaultsFillWhatTheConfigurationLeavesOut(t *testing.T) {
	got, ok := resolveTool(t, map[string]string{".prettierrc": "semi: false\n"}, "a.ts", api.FormatToolPrettier)
	if !ok || got.Settings.LineWidth != 80 || got.Settings.EndOfLine != "lf" {
		t.Fatalf("prettier = %+v", got)
	}
	got, ok = resolveTool(t, map[string]string{"rustfmt.toml": "edition = \"2021\"\n"}, "src/lib.rs", api.FormatToolRustfmt)
	if !ok || got.Settings.LineWidth != 100 || got.Settings.IndentSize != 4 {
		t.Fatalf("rustfmt = %+v", got)
	}
}

func TestAFileWithoutTheToolsSectionDoesNotStopTheSearch(t *testing.T) {
	got, ok := resolveTool(t, map[string]string{
		"package.json":     `{"prettier": {"printWidth": 90}}`,
		"pkg/package.json": `{"name": "pkg"}`,
	}, "pkg/index.js", api.FormatToolPrettier)
	if !ok || got.Configs[0] != "package.json" || got.Settings.LineWidth != 90 {
		t.Fatalf("prettier = %+v", got)
	}
	if _, ok := resolveTool(t, map[string]string{"pyproject.toml": "[tool.ruff]\nline-length = 100\n"}, "a.py", api.FormatToolBlack); ok {
		t.Fatal("a pyproject without [tool.black] configured Black")
	}
}

func TestANearerConfigurationTheHostCannotReadDeclaresNothing(t *testing.T) {
	if got, ok := resolveTool(t, map[string]string{
		".prettierrc":            "printWidth: 120\n",
		"web/prettier.config.js": "export default { printWidth: 100 }\n",
	}, "web/app.ts", api.FormatToolPrettier); ok {
		t.Fatalf("prettier = %+v, want nothing in effect", got)
	}
	if got, ok := resolveTool(t, map[string]string{"biome.json": "{ not json"}, "a.ts", api.FormatToolBiome); ok {
		t.Fatalf("malformed biome.json gave %+v", got)
	}
}

func TestEachFormatIsRead(t *testing.T) {
	cases := []struct {
		files map[string]string
		path  string
		tool  api.FormatTool
		want  Settings
	}{
		{map[string]string{"biome.jsonc": "{\n  // width\n  \"formatter\": {\"lineWidth\": 110, \"indentStyle\": \"space\",},\n}\n"},
			"a.ts", api.FormatToolBiome, Settings{LineWidth: 110, IndentStyle: editorconfig.IndentSpace, IndentSize: 2, EndOfLine: "lf"}},
		{map[string]string{".clang-format": "---\nLanguage: Proto\nColumnLimit: 60\n---\nBasedOnStyle: Microsoft\nUseTab: Never\nLineEnding: CRLF\n"},
			"a.cc", api.FormatToolClangFormat, Settings{LineWidth: 120, IndentStyle: editorconfig.IndentSpace, EndOfLine: "crlf"}},
		{map[string]string{".clang-format": "ColumnLimit: 0\n"},
			"a.cc", api.FormatToolClangFormat, Settings{}},
		{map[string]string{".sqlfluff": "[sqlfluff]\nmax_line_length = 120\n[sqlfluff:indentation]\nindent_unit = tab\n"},
			"q.sql", api.FormatToolSqlfluff, Settings{LineWidth: 120, IndentStyle: editorconfig.IndentTab, IndentSize: 4}},
		{map[string]string{".scalafmt.conf": "version = \"3.8.0\"\nmaxColumn = 100\n"},
			"A.scala", api.FormatToolScalafmt, Settings{LineWidth: 100}},
		{map[string]string{".rubocop.yml": "Layout/LineLength:\n  Max: 100\n"},
			"a.rb", api.FormatToolRubocop, Settings{LineWidth: 100, IndentStyle: editorconfig.IndentSpace, IndentSize: 2}},
		{map[string]string{".swift-format": `{"lineLength": 120, "indentation": {"tabs": 1}}`},
			"a.swift", api.FormatToolSwiftFormat, Settings{LineWidth: 120, IndentStyle: editorconfig.IndentTab, IndentSizeTab: true}},
		{map[string]string{"taplo.toml": "[formatting]\ncolumn_width = 100\nindent_string = \"    \"\ncrlf = true\n"},
			"Cargo.toml", api.FormatToolTaplo, Settings{LineWidth: 100, IndentStyle: editorconfig.IndentSpace, IndentSize: 4, EndOfLine: "crlf"}},
		{map[string]string{".golangci.yml": "version: \"2\"\nformatters:\n  settings:\n    golines:\n      max-len: 120\n"},
			"a.go", api.FormatToolGolangci, Settings{LineWidth: 120}},
		{map[string]string{".golangci.yaml": "version: \"2\"\nlinters:\n  settings:\n    lll:\n      line-length: 140\n"},
			"a.go", api.FormatToolGolangci, Settings{LineWidth: 140}},
		{map[string]string{".golangci.yml": "linters-settings:\n  lll:\n    line-length: 130\n"},
			"a.go", api.FormatToolGolangci, Settings{LineWidth: 130}},
		{map[string]string{".golangci.yml": "linters:\n  enable:\n    - govet\n"},
			"a.go", api.FormatToolGolangci, Settings{}},
		{map[string]string{".formatter.exs": "# line_length: 40\n[inputs: [\"{mix,.formatter}.exs\"], line_length: 110, note: \"line_length: 50\"]\n"},
			"lib/a.ex", api.FormatToolMixFormat, Settings{LineWidth: 110}},
		{map[string]string{".formatter.exs": "[inputs: [\"{mix,.formatter}.exs\"]]\n"},
			"lib/a.ex", api.FormatToolMixFormat, Settings{LineWidth: 98}},
		{map[string]string{"phpcs.xml": `<ruleset><rule ref="Generic.Files.LineLength"><properties><property name="lineLimit" value="120"/></properties></rule></ruleset>`},
			"app/A.php", api.FormatToolPhpcs, Settings{LineWidth: 120}},
		{map[string]string{".phpcs.xml.dist": `<ruleset><rule ref="PSR12"/></ruleset>`},
			"app/A.php", api.FormatToolPhpcs, Settings{}},
		{map[string]string{"checkstyle.xml": `<?xml version="1.0"?><!DOCTYPE module PUBLIC "-//Checkstyle//DTD Checkstyle Configuration 1.3//EN" "https://checkstyle.org/dtds/configuration_1_3.dtd"><module name="Checker"><module name="TreeWalker"><module name="LineLength"><property name="max" value="120"/></module></module></module>`},
			"A.java", api.FormatToolCheckstyle, Settings{LineWidth: 120}},
		{map[string]string{"config/checkstyle/checkstyle.xml": `<module name="Checker"><module name="LineLength"><property name="max" value="110"/></module></module>`},
			"app/src/main/java/com/example/A.java", api.FormatToolCheckstyle, Settings{LineWidth: 110}},
		{map[string]string{"checkstyle.xml": `<module name="Checker"><module name="TreeWalker"/></module>`},
			"A.java", api.FormatToolCheckstyle, Settings{}},
	}
	for _, c := range cases {
		got, ok := resolveTool(t, c.files, c.path, c.tool)
		if !ok || got.Settings != c.want {
			t.Errorf("%s: got %+v (found %v), want %+v", c.tool, got.Settings, ok, c.want)
		}
	}
}

func TestMalformedNewConfigsStopUpwardSearch(t *testing.T) {
	cases := []struct {
		files map[string]string
		path  string
		tool  api.FormatTool
	}{
		{map[string]string{".golangci.yml": "linters-settings:\n  lll:\n    line-length: 120\n", "sub/.golangci.yml": "linters: [unclosed"}, "sub/a.go", api.FormatToolGolangci},
		{map[string]string{".formatter.exs": "[line_length: 100]", "sub/.formatter.exs": "[unclosed"}, "sub/a.ex", api.FormatToolMixFormat},
		{map[string]string{"phpcs.xml": `<ruleset><rule ref="Generic.Files.LineLength"><properties><property name="lineLimit" value="120"/></properties></rule></ruleset>`, "sub/phpcs.xml": `<ruleset><unclosed`}, "sub/a.php", api.FormatToolPhpcs},
		{map[string]string{"config/checkstyle/checkstyle.xml": `<module name="Checker"><module name="LineLength"><property name="max" value="120"/></module></module>`, "sub/config/checkstyle/checkstyle.xml": `<module><unclosed`}, "sub/src/A.java", api.FormatToolCheckstyle},
	}
	for _, c := range cases {
		if got, ok := resolveTool(t, c.files, c.path, c.tool); ok {
			t.Errorf("%s: expected malformed nearer config to stop search, got %+v", c.tool, got)
		}
	}
}

func TestEditorConfigReportsLineWidthAndContributingFiles(t *testing.T) {
	got, ok := resolveTool(t, map[string]string{
		".editorconfig":     "root = true\n[*]\nmax_line_length = 120\n[*.md]\nmax_line_length = off\n",
		"pkg/.editorconfig": "[*.go]\nindent_style = tab\n",
	}, "pkg/main.go", api.FormatToolEditorConfig)
	if !ok || got.Settings.LineWidth != 120 || !slices.Equal(got.Configs, []string{"pkg/.editorconfig", ".editorconfig"}) {
		t.Fatalf("editorconfig = %+v", got)
	}
	got, _ = resolveTool(t, map[string]string{".editorconfig": "[*]\nmax_line_length = 120\n[*.md]\nmax_line_length = off\n"},
		"README.md", api.FormatToolEditorConfig)
	if got.Settings.LineWidth != 0 {
		t.Fatalf("off kept width %d", got.Settings.LineWidth)
	}
}

func padToSize(prefix, padChar, suffix string, targetBytes int) string {
	pad := targetBytes - len(prefix) - len(suffix)
	if pad < 0 {
		panic("padToSize: targetBytes smaller than prefix+suffix")
	}
	return prefix + strings.Repeat(padChar, pad) + suffix
}

func TestOversizedConfigFileStopsSearchAcrossAllParsers(t *testing.T) {
	cases := []struct {
		name      string
		tool      api.FormatTool
		fileName  string
		targetRel string
		parent    string
		atLimit   string
		wantWidth int
	}{
		{
			name:      "json",
			tool:      api.FormatToolPrettier,
			fileName:  ".prettierrc.json",
			targetRel: "sub/a.ts",
			parent:    `{"printWidth": 120}`,
			atLimit:   padToSize(`{"printWidth": 90`, " ", `}`, MaxFileBytes),
			wantWidth: 90,
		},
		{
			name:      "jsonc",
			tool:      api.FormatToolBiome,
			fileName:  "biome.jsonc",
			targetRel: "sub/a.ts",
			parent:    `{"formatter": {"lineWidth": 120}}`,
			atLimit:   padToSize(`{"formatter": {"lineWidth": 90}} //`, "x", ``, MaxFileBytes),
			wantWidth: 90,
		},
		{
			name:      "yaml",
			tool:      api.FormatToolPrettier,
			fileName:  ".prettierrc.yaml",
			targetRel: "sub/a.ts",
			parent:    "printWidth: 120\n",
			atLimit:   padToSize("printWidth: 90\n#", "x", "", MaxFileBytes),
			wantWidth: 90,
		},
		{
			name:      "yaml-documents",
			tool:      api.FormatToolClangFormat,
			fileName:  ".clang-format",
			targetRel: "sub/a.cc",
			parent:    "ColumnLimit: 120\n",
			atLimit:   padToSize("ColumnLimit: 90\n#", "x", "", MaxFileBytes),
			wantWidth: 90,
		},
		{
			name:      "toml",
			tool:      api.FormatToolRustfmt,
			fileName:  "rustfmt.toml",
			targetRel: "sub/lib.rs",
			parent:    "max_width = 120\n",
			atLimit:   padToSize("max_width = 90\n#", "x", "", MaxFileBytes),
			wantWidth: 90,
		},
		{
			name:      "toml-sectioned-pyproject",
			tool:      api.FormatToolBlack,
			fileName:  "pyproject.toml",
			targetRel: "sub/a.py",
			parent:    "[tool.black]\nline-length = 120\n",
			atLimit:   padToSize("[tool.black]\nline-length = 90\n#", "x", "", MaxFileBytes),
			wantWidth: 90,
		},
		{
			name:      "ini",
			tool:      api.FormatToolSqlfluff,
			fileName:  ".sqlfluff",
			targetRel: "sub/a.sql",
			parent:    "[sqlfluff]\nmax_line_length = 120\n",
			atLimit:   padToSize("[sqlfluff]\nmax_line_length = 90\n#", "x", "", MaxFileBytes),
			wantWidth: 90,
		},
		{
			name:      "keyvalue",
			tool:      api.FormatToolScalafmt,
			fileName:  ".scalafmt.conf",
			targetRel: "sub/A.scala",
			parent:    "maxColumn = 120\n",
			atLimit:   padToSize("maxColumn = 90\n#", "x", "", MaxFileBytes),
			wantWidth: 90,
		},
		{
			name:      "elixir-formatter",
			tool:      api.FormatToolMixFormat,
			fileName:  ".formatter.exs",
			targetRel: "sub/a.ex",
			parent:    "[line_length: 120]\n",
			atLimit:   padToSize("[line_length: 90]\n#", "x", "", MaxFileBytes),
			wantWidth: 90,
		},
		{
			name:      "xml-phpcs",
			tool:      api.FormatToolPhpcs,
			fileName:  "phpcs.xml",
			targetRel: "sub/a.php",
			parent:    `<ruleset><rule ref="Generic.Files.LineLength"><properties><property name="lineLimit" value="120"/></properties></rule></ruleset>`,
			atLimit:   padToSize(`<ruleset><rule ref="Generic.Files.LineLength"><properties><property name="lineLimit" value="90"/></properties></rule><!--`, "x", `--></ruleset>`, MaxFileBytes),
			wantWidth: 90,
		},
		{
			name:      "xml-checkstyle",
			tool:      api.FormatToolCheckstyle,
			fileName:  "checkstyle.xml",
			targetRel: "sub/A.java",
			parent:    `<module name="Checker"><module name="LineLength"><property name="max" value="120"/></module></module>`,
			atLimit:   padToSize(`<module name="Checker"><module name="LineLength"><property name="max" value="90"/></module><!--`, "x", `--></module>`, MaxFileBytes),
			wantWidth: 90,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if len(c.atLimit) != MaxFileBytes {
				t.Fatalf("atLimit len = %d, want %d", len(c.atLimit), MaxFileBytes)
			}
			got, ok := resolveTool(t, map[string]string{
				c.fileName:          c.parent,
				"sub/" + c.fileName: c.atLimit,
			}, c.targetRel, c.tool)
			if !ok || got.Settings.LineWidth != c.wantWidth || got.Configs[0] != "sub/"+c.fileName {
				t.Fatalf("at limit: got %+v (ok=%v), want width %d from sub/%s", got, ok, c.wantWidth, c.fileName)
			}

			tooLarge := c.atLimit + " "
			if got, ok := resolveTool(t, map[string]string{
				c.fileName:          c.parent,
				"sub/" + c.fileName: tooLarge,
			}, c.targetRel, c.tool); ok {
				t.Fatalf("one byte above limit: got %+v, want not usable (no defaults, no parent fallback)", got)
			}
		})
	}
}

func TestElixirFormatterRequiresCompleteNumberAndJSONCComments(t *testing.T) {
	// Expression `80 + 20` is not a complete integer literal, so it must not be read as 80.
	got, ok := resolveTool(t, map[string]string{
		".formatter.exs": "[line_length: 80 + 20]\n",
	}, "a.ex", api.FormatToolMixFormat)
	if !ok || got.Settings.LineWidth != 98 {
		t.Fatalf("line_length: 80 + 20 gave %+v (ok=%v), want default 98 (not 80)", got, ok)
	}
	got, ok = resolveTool(t, map[string]string{
		".formatter.exs": "[line_length: 100 # width\n]\n",
	}, "a.ex", api.FormatToolMixFormat)
	if !ok || got.Settings.LineWidth != 100 {
		t.Fatalf("complete number with comment gave %+v (ok=%v), want 100", got, ok)
	}

	// Unterminated block comment in JSONC must be refused.
	if got, ok := resolveTool(t, map[string]string{
		"biome.jsonc": `{"formatter": {"lineWidth": 100}} /* unterminated`,
	}, "a.ts", api.FormatToolBiome); ok {
		t.Fatalf("unterminated JSONC comment gave %+v, want refusal", got)
	}

	// Block comment splitting digits must separate tokens with a space, not join 1/*x*/20 into 120.
	if got, ok := resolveTool(t, map[string]string{
		"biome.jsonc": `{"formatter": {"lineWidth": 1/*x*/20}}`,
	}, "a.ts", api.FormatToolBiome); ok {
		t.Fatalf("1/*x*/20 in JSONC gave %+v, want refusal", got)
	}

	// Valid block comment separating tokens still works.
	got, ok = resolveTool(t, map[string]string{
		"biome.jsonc": `{"formatter": /* ok */ {"lineWidth": 110, /* trailing */}}`,
	}, "a.ts", api.FormatToolBiome)
	if !ok || got.Settings.LineWidth != 110 {
		t.Fatalf("valid JSONC block comments gave %+v (ok=%v), want 110", got, ok)
	}
}
