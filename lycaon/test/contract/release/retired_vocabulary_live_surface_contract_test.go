package contract

import (
	"bytes"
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

// lineageField records the rejection code a command disposition replaced; it
// names a retired code by design.
const lineageField = "existing_rejection_code"

// otherVocabularyFields hold words of their own vocabulary that a retired tool
// may share, or name a retired tool because that is their subject.
var otherVocabularyFields = []string{"tags", "keywords", "category", "chunk_strategy_default", "kind", "retired_tool"}

// Nothing the retirement record retires stays live. A retired rejection code
// has no registry entry, curated observation, pack file keyed by it or pack
// value naming it. A retired host fact, anchor or workflow term is no pack key
// or value. A retired tool is no pack value, has no offered schema and no
// contract outside the command operations, and survives as a command program
// only when its recorded successor is command. A released workflow keeps its
// published bytes. Prompt mentions of retired tools are the render matrices'
// concern.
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

	tags := postV1Tags(t, root)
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
		if used := retiredToolValues(document, "", ""); len(used) > 0 && !releasedWorkflow(t, root, tags, rel) {
			t.Errorf("%s names retired tools: %v", rel, used)
		}
		return nil
	}))

	schemas, _, err := extpacks.LoadEffectiveToolSchemas(extpackstest.StockCatalog(t))
	contractcheck.FailErr(t, "load tool schemas", err)
	language, err := toolcontract.ReadOnlyLanguageV1()
	contractcheck.FailErr(t, "load command language", err)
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
		}
	}
}

// retiredIdentifiers lists every key or string value in a decoded document that
// is a retired identifier, outside the disposition lineage field.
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
			if key == lineageField {
				continue
			}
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

// retiredToolValues lists the string values that name a retired tool. Keys are
// left out: tables of recorded history are keyed by the names they recorded, and
// the catalog build refuses a profile grant of a retired tool.
func retiredToolValues(node any, at, field string) []string {
	var out []string
	switch typed := node.(type) {
	case map[string]any:
		for key, value := range typed {
			out = append(out, retiredToolValues(value, at+"."+key, key)...)
		}
	case []any:
		for _, value := range typed {
			out = append(out, retiredToolValues(value, at+"[]", field)...)
		}
	case string:
		if slices.Contains(toolcontract.RetiredNames(), typed) && !slices.Contains(otherVocabularyFields, field) {
			out = append(out, typed+" at "+at)
		}
	}
	return out
}

// releasedWorkflow reports a workflow file whose bytes a release published.
func releasedWorkflow(t *testing.T, root string, tags []string, rel string) bool {
	t.Helper()
	if filepath.Base(rel) != "workflow.yaml" {
		return false
	}
	current := mustReadFile(t, filepath.Join(root, rel))
	return slices.ContainsFunc(tags, func(tag string) bool {
		path := filepath.ToSlash(rel)
		return len(gitOutput(t, root, "ls-tree", tag, "--", path)) > 0 && bytes.Equal(gitOutput(t, root, "show", tag+":"+path), current)
	})
}
