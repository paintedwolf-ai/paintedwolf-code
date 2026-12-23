package contract

import (
	"encoding/json"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// Nothing the retirement record retires stays live. A retired rejection code
// has no registry entry, curated observation, pack file keyed by it or pack
// value naming it. A retired host fact, anchor or workflow term is no pack key
// or value. A retired tool has no offered schema and no contract outside the
// command operations, and survives as a command program only when its recorded
// successor is command. Prompt mentions of retired tools are the render
// matrices' concern.
func TestRetiredVocabularyHasNoLiveSurface(t *testing.T) {
	root := contractcheck.RepoRoot(t)
	var record struct {
		Vocabularies map[string]map[string]json.RawMessage `json:"vocabularies"`
	}
	contractcheck.FailErr(t, "decode retirement record",
		json.Unmarshal(mustReadFile(t, filepath.Join(root, "schemas", "agent-public-retirements.json")), &record))
	retiredPolicyPath := filepath.Join(root, "lycaon", "config", "packs", "painted-wolf", "platform", "host", "retired-policy-codes.yaml")
	retiredPolicyRel, _ := filepath.Rel(root, retiredPolicyPath)
	retiredCodes, err := policycode.ParseRetired(mustReadFile(t, retiredPolicyPath))
	contractcheck.FailErr(t, "decode retired policy codes", err)
	identifiers := map[string]string{}
	for code := range retiredCodes {
		identifiers[code] = "rejection_codes"
	}
	for _, kind := range []string{"host_facts", "anchors", "workflow_terms"} {
		for name := range record.Vocabularies[kind] {
			identifiers[name] = kind
		}
	}
	tools := record.Vocabularies["tools"]
	if len(retiredCodes) == 0 || len(tools) == 0 {
		t.Fatal("the retirement record retires no rejection code or no tool")
	}

	registry, err := guidance.LoadHintConfigStock()
	contractcheck.FailErr(t, "load hint registry", err)
	for code := range retiredCodes {
		if _, live := registry.HintCodes[code]; live {
			t.Errorf("retired code %s is registered", code)
		}
		if obs, curated := toolrejection.CuratedObservation(code); curated {
			t.Errorf("retired code %s keeps curated observation %q", code, obs)
		}
	}

	packs := filepath.Join(root, "lycaon", "config", "packs")
	contractcheck.FailErr(t, "walk packs", filepath.WalkDir(packs, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if rel == retiredPolicyRel {
			return nil
		}
		stem := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		if kind, retired := identifiers[stem]; retired {
			t.Errorf("%s is keyed by retired %s %s", rel, kind, stem)
		}
		var document any
		switch filepath.Ext(path) {
		case ".json":
			err = json.Unmarshal(mustReadFile(t, path), &document)
		case ".yaml", ".yml":
			err = yaml.Unmarshal(mustReadFile(t, path), &document)
		default:
			return nil
		}
		if err != nil {
			return nil // Templates and fixtures that are not one document carry no identifiers.
		}
		for _, hit := range retiredIdentifiers(document, "", identifiers) {
			t.Errorf("%s names %s", rel, hit)
		}
		return nil
	}))

	schemas, _, err := extpacks.LoadEffectiveToolSchemas(extpackstest.StockCatalog(t))
	contractcheck.FailErr(t, "load tool schemas", err)
	language, err := toolcontract.ReadOnlyLanguageV1()
	contractcheck.FailErr(t, "load command language", err)
	everyEffect := toolcontract.ReachMarks(true, toolcontract.AllCommandEffects())
	everyEffect["command"] = true
	for name := range tools {
		if _, offered := schemas.Tools[name]; offered {
			t.Errorf("retired tool %s has an offered schema", name)
		}
		if _, live := toolcontract.Lookup(name); live && !toolcontract.IsCommandOperation(name) {
			t.Errorf("retired tool %s keeps a contract outside the command operations", name)
		}
		for _, program := range []string{name, strings.ReplaceAll(name, "_", "-")} {
			if slices.Contains(language.Language.RequiredCommands, program) && !toolcontract.RetiredToCommand(name) {
				t.Errorf("retired tool %s survives as program %s without a command successor", name, program)
			}
			if slices.Contains(language.Language.RequiredCommands, program) || hasReplacementForm(name) {
				continue
			}
			if toolcontract.CommandLanguageReachable(program, everyEffect) {
				t.Errorf("retired tool %s is reachable as program %s", name, program)
			}
			if forms := toolcontract.HyphenatedCommandFormsIn("`" + program + "`"); len(forms) > 0 {
				t.Errorf("retired tool %s is recognized as program %v", name, forms)
			}
		}
	}
}

// hasReplacementForm reports whether a retired tool names the programs that took
// its place; its name then resolves to them.
func hasReplacementForm(name string) bool {
	forms, _ := toolcontract.RetiredCommandForms(name)
	return len(forms) > 0
}

// retiredIdentifiers lists every key or string value in a decoded document that
// is a retired identifier.
func retiredIdentifiers(node any, at string, identifiers map[string]string) []string {
	var out []string
	note := func(value, where string) {
		if kind, retired := identifiers[value]; retired {
			out = append(out, "retired "+kind+" "+value+" at "+where)
		}
	}
	switch typed := node.(type) {
	case map[string]any:
		for key, value := range typed {
			note(key, at+"."+key)
			out = append(out, retiredIdentifiers(value, at+"."+key, identifiers)...)
		}
	case []any:
		for _, value := range typed {
			out = append(out, retiredIdentifiers(value, at+"[]", identifiers)...)
		}
	case string:
		note(typed, at)
	}
	return out
}
