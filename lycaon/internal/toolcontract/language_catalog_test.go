package toolcontract_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestLanguageV1SnapshotsAreDetached(t *testing.T) {
	first, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "first catalog", err)
	first.Commands[0].Name = "changed"
	first.Language.Limits[0].Maximum = 0
	second, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "second catalog", err)
	if second.Commands[0].Name == "changed" || second.Language.Limits[0].Maximum == 0 {
		t.Fatal("catalog snapshots share mutable facts")
	}
	if _, ok := second.CommandHelp("does-not-exist"); ok {
		t.Fatal("unknown utility returned help")
	}
}

func TestReplacedRoutineSchemasSelectsOnlyReplacedTools(t *testing.T) {
	c := toolcontract.LanguageCatalog{Tools: []toolcontract.ToolDisposition{
		{Tool: "read", Disposition: toolcontract.DispositionReplaceRoutineSchema, Command: "cat/head/tail"},
		{Tool: "edit", Disposition: "retain-structured-and-command", Command: "edit"},
		{Tool: "verify", Disposition: "retain-domain-structured"},
	}}
	got := c.ReplacedRoutineSchemas()
	if len(got) != 1 || got["read"] != "cat/head/tail" {
		t.Fatalf("replaced schemas = %v", got)
	}

	stock, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "catalog", err)
	replaced := stock.ReplacedRoutineSchemas()
	if replaced["grep"] == "" || replaced["write"] == "" {
		t.Fatalf("stock catalog lost routine replacements: %v", replaced)
	}
	if _, ok := replaced["command"]; ok {
		t.Fatal("the primary command surface cannot replace itself")
	}
}

func TestLanguageV1PreservesDialectAndPublicationChoices(t *testing.T) {
	c, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "catalog", err)
	for _, expected := range []struct {
		name, flag, role string
		arity            int
	}{
		{"sed", "-i", "backup-suffix", -1}, {"stat", "-c", "gnu-format", 1}, {"stat", "-f", "bsd-format", 1}, {"base64", "-D", "boolean", 0}, {"rg", "-r", "replacement", 1}, {"grep", "-r", "boolean", 0}, {"jq", "--argjson", "name-json-pair", 2},
	} {
		found := false
		for _, command := range c.Commands {
			if command.Name != expected.name {
				continue
			}
			for _, form := range command.Forms {
				for _, flag := range form.Spellings {
					if flag == expected.flag && form.ValueRole == expected.role && form.Arity == expected.arity {
						found = true
					}
				}
			}
		}
		if !found {
			t.Errorf("missing typed form %+v", expected)
		}
	}
	for _, limit := range c.Language.Limits {
		if limit.ID == "preview_bytes" && (limit.Exceeded != "" || !strings.Contains(limit.Overflow, "truncate preview")) {
			t.Fatal("preview limit interrupts streams")
		}
		if limit.ID == "editable_file_bytes" && limit.Exceeded != "EDIT_FILE_TOO_LARGE" {
			t.Fatal("editable file owner code changed")
		}
	}
	var golden struct {
		Cases []struct {
			ID       string          `json:"id"`
			Program  string          `json:"program"`
			Expected json.RawMessage `json:"expected"`
		} `json:"golden_programs"`
	}
	testutil.FailErr(t, "golden cases", json.Unmarshal(c.Contracts["golden"], &golden))
	if len(golden.Cases) < 45 {
		t.Fatalf("missing concrete program cases: %d", len(golden.Cases))
	}
	for _, fixture := range golden.Cases {
		if fixture.ID == "" || fixture.Program == "" || len(fixture.Expected) == 0 {
			t.Fatal("incomplete authored program fixture")
		}
	}
}

func TestLanguageCatalogDecoderRejectsUnknownAndFutureShapes(t *testing.T) {
	for _, data := range []string{
		`{"version":1,"language":{"version":1}}`,
		`{"version":3,"language":{"version":3}}`,
		`{"version":2,"language":{"version":1}}`,
		`{"version":2,"typo":true}`,
		`{} {}`,
	} {
		if _, err := toolcontract.DecodeLanguageCatalog([]byte(data)); err == nil {
			t.Fatalf("admitted unknown shape %s", data)
		}
	}
}
