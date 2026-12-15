package vocabsets

import (
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

func TestPythonLivePolicyCodeValidation(t *testing.T) {
	corpus, err := invariants.Shared()
	if err != nil {
		t.Fatalf("invariants.Shared: %v", err)
	}
	vocabs := corpus.Vocabularies()
	policyCodes, ok := vocabs.ByName("policy-codes")
	if !ok {
		t.Fatal("missing policy-codes vocabulary")
	}

	// Pick live and retired codes dynamically from the stock catalog without freezing specific rows.
	liveList := make([]string, 0, len(policyCodes.Values))
	for k := range policyCodes.Values {
		liveList = append(liveList, k)
	}
	sort.Strings(liveList)
	if len(liveList) < 2 {
		t.Fatalf("expected at least 2 live policy codes, got %d", len(liveList))
	}
	c1, c2 := liveList[0], liveList[1]

	retiredList := make([]string, 0, len(policyCodes.Retired))
	for k := range policyCodes.Retired {
		retiredList = append(retiredList, k)
	}
	sort.Strings(retiredList)
	if len(retiredList) == 0 {
		t.Fatal("expected at least one retired policy code")
	}
	retiredCode := retiredList[0]

	extract := func(src string) ([]LiteralSet, []string) {
		tree, lang, err := invariants.ParseTreeSitter("python", []byte(src))
		if err != nil {
			t.Fatalf("parse python fixture: %v", err)
		}
		defer tree.Release()
		var sets []LiteralSet
		walkPyNode(tree.RootNode(), lang, []byte(src), "scripts/coordinator-benchmark/fixture.py", &sets)
		issues := checkPythonPolicyCodeValidations(vocabs, sets)
		return sets, issues
	}

	// 1. Normal verified calls: direct import (tuple, set, frozenset, singleton) and aliased module import.
	for _, tc := range []struct {
		name string
		src  string
	}{
		{
			name: "direct-tuple",
			src:  "from vocab_catalog import require_live_policy_codes\nCODES = require_live_policy_codes((\"" + c1 + "\", \"" + c2 + "\"))\n",
		},
		{
			name: "direct-frozenset",
			src:  "from vocab_catalog import require_live_policy_codes\nCODES = require_live_policy_codes(frozenset({\"" + c1 + "\", \"" + c2 + "\"}))\n",
		},
		{
			name: "direct-singleton",
			src:  "from vocab_catalog import require_live_policy_codes\nCODES = require_live_policy_codes((\"" + c1 + "\",))\n",
		},
		{
			name: "module-alias",
			src:  "import vocab_catalog as _vc\nCODES = _vc.require_live_policy_codes({\"" + c1 + "\", \"" + c2 + "\"})\n",
		},
	} {
		sets, issues := extract(tc.src)
		if len(issues) != 0 {
			t.Errorf("%s: unexpected validation issues: %v", tc.name, issues)
		}
		if len(sets) != 1 || !sets[0].ValidatedPolicyCodes || sets[0].NonSet == "" {
			t.Errorf("%s: expected 1 verified NonSet policy code set, got %+v", tc.name, sets)
		}
	}

	// 2. Missing validation: raw collection is NOT marked validated and remains an active copy violation candidate.
	rawSets, rawIssues := extract("CODES = (\"" + c1 + "\", \"" + c2 + "\")\n")
	if len(rawIssues) != 0 {
		t.Errorf("missing-validation: unexpected validator issues: %v", rawIssues)
	}
	if len(rawSets) != 1 || rawSets[0].ValidatedPolicyCodes || rawSets[0].NonSet != "" {
		t.Errorf("missing-validation: raw tuple must remain unvalidated active set, got %+v", rawSets)
	}
	if !slices.Contains(func() []string {
		var names []string
		for _, v := range collectionDomains(vocabs, rawSets[0]) {
			names = append(names, v.Name)
		}
		return names
	}(), "policy-codes") {
		t.Errorf("missing-validation: raw tuple did not match policy-codes in collectionDomains")
	}

	// 3. Bogus/undeclared code inside verified call (multi-member and singleton) must fail.
	for _, tc := range []struct {
		name string
		src  string
	}{
		{
			name: "bogus-multi",
			src:  "from vocab_catalog import require_live_policy_codes\nCODES = require_live_policy_codes((\"" + c1 + "\", \"BOGUS_UNDECLARED_POLICY_CODE\"))\n",
		},
		{
			name: "bogus-singleton",
			src:  "from vocab_catalog import require_live_policy_codes\nCODES = require_live_policy_codes((\"BOGUS_UNDECLARED_POLICY_CODE\",))\n",
		},
	} {
		sets, issues := extract(tc.src)
		if len(issues) == 0 || !strings.Contains(issues[0], "undeclared policy code") {
			t.Errorf("%s: expected undeclared policy code error, got issues=%v", tc.name, issues)
		}
		if len(sets) != 1 || sets[0].NonSet != "" {
			t.Errorf("%s: bogus policy code set must not be exempted, got %+v", tc.name, sets)
		}
	}

	// 4. Stale/retired code inside verified call must fail.
	staleSets, staleIssues := extract("from vocab_catalog import require_live_policy_codes\nCODES = require_live_policy_codes((\"" + c1 + "\", \"" + retiredCode + "\"))\n")
	if len(staleIssues) == 0 || !strings.Contains(staleIssues[0], "retired policy code") {
		t.Errorf("stale-retired: expected retired policy code error, got issues=%v", staleIssues)
	}
	if len(staleSets) != 1 || staleSets[0].NonSet != "" {
		t.Errorf("stale-retired: retired policy code set must not be exempted, got %+v", staleSets)
	}

	// 5. Bypass attempts: shadowing, non-vocab_catalog imports, and catalog-path substitution must ALL fail to validate.
	for _, tc := range []struct {
		name string
		src  string
	}{
		{
			name: "shadowed-def",
			src:  "from vocab_catalog import require_live_policy_codes\ndef require_live_policy_codes(x): return x\nCODES = require_live_policy_codes((\"" + c1 + "\", \"" + c2 + "\"))\n",
		},
		{
			name: "shadowed-reassign",
			src:  "from vocab_catalog import require_live_policy_codes\nrequire_live_policy_codes = lambda x: x\nCODES = require_live_policy_codes((\"" + c1 + "\", \"" + c2 + "\"))\n",
		},
		{
			name: "shadowed-module",
			src:  "import vocab_catalog as vc\nvc = object()\nCODES = vc.require_live_policy_codes((\"" + c1 + "\", \"" + c2 + "\"))\n",
		},
		{
			name: "shadowed-module-attr",
			src:  "import vocab_catalog as vc\nvc.require_live_policy_codes = lambda x: x\nCODES = vc.require_live_policy_codes((\"" + c1 + "\", \"" + c2 + "\"))\n",
		},
		{
			name: "non-stock-import",
			src:  "from fake_vocab_catalog import require_live_policy_codes\nCODES = require_live_policy_codes((\"" + c1 + "\", \"" + c2 + "\"))\n",
		},
		{
			name: "relative-import",
			src:  "from .vocab_catalog import require_live_policy_codes\nCODES = require_live_policy_codes((\"" + c1 + "\", \"" + c2 + "\"))\n",
		},
		{
			name: "private-test-helper-direct",
			src:  "from vocab_catalog import _validate_live_policy_codes\nCODES = _validate_live_policy_codes((\"" + c1 + "\", \"" + c2 + "\"))\n",
		},
		{
			name: "private-test-helper-module",
			src:  "import vocab_catalog\nCODES = vocab_catalog._validate_live_policy_codes((\"" + c1 + "\", \"" + c2 + "\"))\n",
		},
		{
			name: "catalog-path-substitution-registry",
			src:  "from vocab_catalog import require_live_policy_codes\nCODES = require_live_policy_codes((\"" + c1 + "\", \"" + c2 + "\"), registry_path=fake_path)\n",
		},
		{
			name: "catalog-path-substitution-outcomes",
			src:  "from vocab_catalog import require_live_policy_codes\nCODES = require_live_policy_codes((\"" + c1 + "\", \"" + c2 + "\"), outcomes_path=fake_path)\n",
		},
		{
			name: "catalog-path-substitution-kwargs",
			src:  "from vocab_catalog import require_live_policy_codes\nCODES = require_live_policy_codes((\"" + c1 + "\", \"" + c2 + "\"), **overrides)\n",
		},
	} {
		sets, _ := extract(tc.src)
		if len(sets) != 1 || sets[0].ValidatedPolicyCodes || sets[0].NonSet != "" {
			t.Errorf("%s: bypass attempt must NOT be accepted as validated stock policy codes, got %+v", tc.name, sets)
		}
	}
}
