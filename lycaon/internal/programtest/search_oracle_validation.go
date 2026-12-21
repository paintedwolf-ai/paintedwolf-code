package programtest

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

// ValidateInventoryCoverage enforces exact set parity against the pinned
// upstream inventories and proves every flag, action (including aliases),
// option, and DSL term is exercised in its parsed position.
func ValidateInventoryCoverage(fzf FzfInventory, rt ReadtagsInventory, oracles UpstreamOracleSuite, matrix AcceptanceMatrix) error {
	authFzf, err := LoadFzfInventory()
	if err != nil {
		return fmt.Errorf("load authoritative fzf inventory: %w", err)
	}
	authRT, err := LoadReadtagsInventory()
	if err != nil {
		return fmt.Errorf("load authoritative readtags inventory: %w", err)
	}
	if err := checkFzfInventoryParity(fzf, authFzf); err != nil {
		return err
	}
	if err := checkReadtagsInventoryParity(rt, authRT); err != nil {
		return err
	}

	knownFixtures := make(map[string]struct{}, len(oracles.Oracles)+len(matrix.HostFixtures)+len(matrix.AuthorityFixtures))
	oracleByID := make(map[string]UpstreamOracleCase, len(oracles.Oracles))
	for _, o := range oracles.Oracles {
		if o.ID == "" || o.Gate == "" || o.Source != "upstream_oracle" {
			return fmt.Errorf("invalid oracle entry: %+v", o)
		}
		if len(o.StdoutSHA256) != 64 {
			return fmt.Errorf("oracle %s missing 64-hex stdout_sha256", o.ID)
		}
		rawOut, err := hex.DecodeString(o.StdoutHex)
		if err != nil {
			return fmt.Errorf("oracle %s invalid stdout_hex: %w", o.ID, err)
		}
		if o.StdoutFullLen == 0 || o.StdoutFullLen == len(rawOut) {
			sum := sha256.Sum256(rawOut)
			if hex.EncodeToString(sum[:]) != o.StdoutSHA256 {
				return fmt.Errorf("oracle %s stdout_sha256 mismatch: got %s, computed %x", o.ID, o.StdoutSHA256, sum)
			}
		}
		knownFixtures[o.ID] = struct{}{}
		oracleByID[o.ID] = o
	}
	for _, hf := range matrix.HostFixtures {
		if hf.ID == "" || hf.Gate == "" || hf.Runner == "" {
			return fmt.Errorf("invalid host fixture: %+v", hf)
		}
		knownFixtures[hf.ID] = struct{}{}
	}
	authByID := make(map[string]AuthorityFixtureEntry, len(matrix.AuthorityFixtures))
	for _, af := range matrix.AuthorityFixtures {
		if af.ID == "" || af.Gate == "" || len(af.Argv) == 0 || len(af.Grants) == 0 || af.ExpectedCleanup == "" {
			return fmt.Errorf("incomplete authority fixture: %+v", af)
		}
		if af.ExpectedDecision != "admit" && af.ExpectedDecision != "refuse" {
			return fmt.Errorf("authority fixture %s invalid expected_decision %q", af.ID, af.ExpectedDecision)
		}
		if af.ExpectedDecision == "refuse" && af.ExpectedRefusalCode == "" {
			return fmt.Errorf("authority fixture %s refuses without expected_refusal_code", af.ID)
		}
		knownFixtures[af.ID] = struct{}{}
		authByID[af.ID] = af
	}
	if err := validateMatrixGates(matrix, knownFixtures); err != nil {
		return err
	}
	if err := validateFzfCoverage(fzf, oracles, oracleByID, authByID); err != nil {
		return err
	}
	return validateReadtagsCoverage(rt, oracleByID, knownFixtures, authByID)
}

func validateMatrixGates(matrix AcceptanceMatrix, knownFixtures map[string]struct{}) error {
	seenGates := make(map[string]bool, 14)
	for _, g := range matrix.Gates {
		if len(g.Fixtures) == 0 {
			return fmt.Errorf("gate %s has no fixtures", g.ID)
		}
		for _, fid := range g.Fixtures {
			if fid == "" {
				return fmt.Errorf("gate:%s missing fixture_id", g.ID)
			}
			if _, ok := knownFixtures[fid]; !ok {
				return fmt.Errorf("gate:%s references unknown fixture_id %q", g.ID, fid)
			}
		}
		seenGates[g.ID] = true
	}
	for i := 1; i <= 14; i++ {
		gid := fmt.Sprintf("A%02d", i)
		if !seenGates[gid] {
			return fmt.Errorf("acceptance matrix missing required gate %s", gid)
		}
	}
	return nil
}

func requireAuthorityFixture(authByID map[string]AuthorityFixtureEntry, owner, fid, wantDecision string) error {
	af, ok := authByID[fid]
	if !ok {
		return fmt.Errorf("%s must reference a concrete authority_fixture, got %q", owner, fid)
	}
	if wantDecision != "" && af.ExpectedDecision != wantDecision {
		return fmt.Errorf("%s fixture %s has decision %q, want %q", owner, fid, af.ExpectedDecision, wantDecision)
	}
	return nil
}

func checkExactSet(owner string, got, want map[string]struct{}) error {
	var missing, extra []string
	for k := range want {
		if _, ok := got[k]; !ok {
			missing = append(missing, k)
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			extra = append(extra, k)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 || len(extra) > 0 {
		return fmt.Errorf("%s set mismatch: missing=%v extra=%v", owner, missing, extra)
	}
	return nil
}

func checkFlagSetParity(owner string, got, want []CompatibilityFlagEntry) error {
	wantByCanon := make(map[string]map[string]struct{}, len(want))
	for _, e := range want {
		s := make(map[string]struct{}, len(e.Spellings))
		for _, sp := range e.Spellings {
			s[sp] = struct{}{}
		}
		wantByCanon[e.Canonical] = s
	}
	gotCanons := make(map[string]struct{}, len(got))
	wantCanons := make(map[string]struct{}, len(want))
	for c := range wantByCanon {
		wantCanons[c] = struct{}{}
	}
	for _, e := range got {
		if _, dup := gotCanons[e.Canonical]; dup {
			return fmt.Errorf("%s duplicate canonical %q", owner, e.Canonical)
		}
		gotCanons[e.Canonical] = struct{}{}
		if wantSpellings, ok := wantByCanon[e.Canonical]; ok {
			gotSpellings := make(map[string]struct{}, len(e.Spellings))
			for _, sp := range e.Spellings {
				gotSpellings[sp] = struct{}{}
			}
			if err := checkExactSet(owner+":"+e.Canonical+":spellings", gotSpellings, wantSpellings); err != nil {
				return err
			}
		}
	}
	return checkExactSet(owner, gotCanons, wantCanons)
}

func checkFzfInventoryParity(got, want FzfInventory) error {
	if err := checkFlagSetParity("fzf.flags", got.Flags, want.Flags); err != nil {
		return err
	}
	wantByCanon := make(map[string]map[string]struct{}, len(want.Actions))
	wantCanons := make(map[string]struct{}, len(want.Actions))
	for _, a := range want.Actions {
		wantCanons[a.Canonical] = struct{}{}
		s := make(map[string]struct{}, len(a.Spellings))
		for _, sp := range a.Spellings {
			s[sp] = struct{}{}
		}
		wantByCanon[a.Canonical] = s
	}
	gotCanons := make(map[string]struct{}, len(got.Actions))
	for _, a := range got.Actions {
		if _, dup := gotCanons[a.Canonical]; dup {
			return fmt.Errorf("fzf.actions duplicate canonical %q", a.Canonical)
		}
		gotCanons[a.Canonical] = struct{}{}
		if wantSpellings, ok := wantByCanon[a.Canonical]; ok {
			gotSpellings := make(map[string]struct{}, len(a.Spellings))
			for _, sp := range a.Spellings {
				gotSpellings[sp] = struct{}{}
			}
			if err := checkExactSet("fzf.actions:"+a.Canonical+":spellings", gotSpellings, wantSpellings); err != nil {
				return err
			}
		}
	}
	return checkExactSet("fzf.actions", gotCanons, wantCanons)
}

func checkReadtagsInventoryParity(got, want ReadtagsInventory) error {
	if err := checkFlagSetParity("readtags.options", got.Options, want.Options); err != nil {
		return err
	}
	wantKinds := make(map[string]struct{}, len(want.DSLTerms))
	gotKinds := make(map[string]struct{}, len(got.DSLTerms))
	for k := range want.DSLTerms {
		wantKinds[k] = struct{}{}
	}
	for k := range got.DSLTerms {
		gotKinds[k] = struct{}{}
	}
	if err := checkExactSet("readtags.dsl_terms.kinds", gotKinds, wantKinds); err != nil {
		return err
	}
	for kind, wantTerms := range want.DSLTerms {
		wantSet := make(map[string]struct{}, len(wantTerms))
		for _, t := range wantTerms {
			wantSet[t.Term] = struct{}{}
		}
		gotSet := make(map[string]struct{}, len(got.DSLTerms[kind]))
		for _, t := range got.DSLTerms[kind] {
			if _, dup := gotSet[t.Term]; dup {
				return fmt.Errorf("readtags.dsl_terms:%s duplicate term %q", kind, t.Term)
			}
			gotSet[t.Term] = struct{}{}
		}
		if err := checkExactSet("readtags.dsl_terms:"+kind, gotSet, wantSet); err != nil {
			return err
		}
	}
	return nil
}

func validateFzfCoverage(fzf FzfInventory, oracles UpstreamOracleSuite, oracleByID map[string]UpstreamOracleCase, authByID map[string]AuthorityFixtureEntry) error {
	for _, f := range fzf.Flags {
		o, ok := oracleByID[f.FixtureID]
		if !ok {
			return fmt.Errorf("fzf:%s must reference a pinned upstream oracle, got %q", f.Canonical, f.FixtureID)
		}
		if o.Command != "fzf" {
			return fmt.Errorf("fzf:%s oracle %s command is %q, want fzf", f.Canonical, o.ID, o.Command)
		}
		parsedOpts, _ := parseFzfArgv(o.Argv)
		matched := false
		for _, sp := range f.Spellings {
			if _, ok := parsedOpts[sp]; ok {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("fzf:%s oracle %s argv %v does not exercise any flag spelling in %v in option position", f.Canonical, o.ID, o.Argv, f.Spellings)
		}
	}
	for _, act := range fzf.Actions {
		o, ok := oracleByID[act.FixtureID]
		if !ok {
			return fmt.Errorf("fzf-action:%s must reference a pinned upstream oracle, got %q", act.Canonical, act.FixtureID)
		}
		if o.Command != "fzf" {
			return fmt.Errorf("fzf-action:%s oracle %s command is %q, want fzf", act.Canonical, o.ID, o.Command)
		}
		if o.ExerciseKind != "parse_only" {
			return fmt.Errorf("fzf-action:%s oracle %s must be labeled exercise_kind=parse_only, got %q", act.Canonical, o.ID, o.ExerciseKind)
		}
		_, binds := parseFzfArgv(o.Argv)
		parsedActions := parseFzfBindActions(binds)
		for _, sp := range act.Spellings {
			hasArg, ok := parsedActions[sp]
			if !ok {
				return fmt.Errorf("fzf-action:%s oracle %s argv %v does not exercise action spelling %q in --bind position", act.Canonical, o.ID, o.Argv, sp)
			}
			if hasArg != act.TakesArg {
				return fmt.Errorf("fzf-action:%s oracle %s spelling %q has_arg=%v, want %v", act.Canonical, o.ID, sp, hasArg, act.TakesArg)
			}
		}
	}
	ptyInteractiveCount := 0
	for _, o := range oracles.Oracles {
		if o.ExerciseKind == "pty_interactive" {
			if o.PtyKeysHex == "" {
				return fmt.Errorf("pty_interactive oracle %s missing pty_keys_hex", o.ID)
			}
			ptyInteractiveCount++
		}
	}
	if ptyInteractiveCount < 10 {
		return fmt.Errorf("expected at least 10 pty_interactive fzf oracles, got %d", ptyInteractiveCount)
	}
	for _, p := range fzf.HostPolicyDifferences {
		if err := requireAuthorityFixture(authByID, "fzf-policy:"+p.ID+":allowed", p.AllowedFixture, "admit"); err != nil {
			return err
		}
		wantDenied := "refuse"
		if p.ID == "policy-fzf-ambient-env" {
			wantDenied = "admit"
		}
		if err := requireAuthorityFixture(authByID, "fzf-policy:"+p.ID+":denied", p.DeniedFixture, wantDenied); err != nil {
			return err
		}
	}
	return nil
}

func validateReadtagsCoverage(rt ReadtagsInventory, oracleByID map[string]UpstreamOracleCase, knownFixtures map[string]struct{}, authByID map[string]AuthorityFixtureEntry) error {
	rtArity := make(map[string]int, len(rt.Options)*2)
	for _, opt := range rt.Options {
		for _, sp := range opt.Spellings {
			rtArity[sp] = opt.Arity
		}
	}
	for _, opt := range rt.Options {
		if opt.Canonical == "--project-tags" {
			if _, ok := knownFixtures[opt.FixtureID]; !ok {
				return fmt.Errorf("readtags:%s references unknown fixture_id %q", opt.Canonical, opt.FixtureID)
			}
			continue
		}
		o, ok := oracleByID[opt.FixtureID]
		if !ok {
			return fmt.Errorf("readtags:%s must reference a pinned upstream oracle, got %q", opt.Canonical, opt.FixtureID)
		}
		if o.Command != "readtags" {
			return fmt.Errorf("readtags:%s oracle %s command is %q, want readtags", opt.Canonical, o.ID, o.Command)
		}
		parsedOpts, _ := parseReadtagsArgv(o.Argv, rtArity)
		matched := false
		for _, sp := range opt.Spellings {
			if _, ok := parsedOpts[sp]; ok {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("readtags:%s oracle %s argv %v does not exercise any option spelling in %v in option position", opt.Canonical, o.ID, o.Argv, opt.Spellings)
		}
	}
	for kind, terms := range rt.DSLTerms {
		for _, term := range terms {
			o, ok := oracleByID[term.FixtureID]
			if !ok {
				return fmt.Errorf("readtags-dsl:%s:%s must reference a pinned upstream oracle, got %q", kind, term.Term, term.FixtureID)
			}
			if o.Command != "readtags" {
				return fmt.Errorf("readtags-dsl:%s:%s oracle %s command is %q, want readtags", kind, term.Term, o.ID, o.Command)
			}
			_, exprsByKind := parseReadtagsArgv(o.Argv, rtArity)
			exprs := exprsByKind[kind]
			if len(exprs) == 0 {
				return fmt.Errorf("readtags-dsl:%s:%s oracle %s argv %v has no %s expression option", kind, term.Term, o.ID, o.Argv, kind)
			}
			matched := false
			for _, expr := range exprs {
				if readtagsExprExercisesTerm(expr, term.Term) {
					matched = true
					break
				}
			}
			if !matched {
				return fmt.Errorf("readtags-dsl:%s:%s oracle %s argv %v does not exercise term %q in parsed %s expression", kind, term.Term, o.ID, o.Argv, term.Term, kind)
			}
		}
	}
	for _, p := range rt.HostPolicyDifferences {
		if err := requireAuthorityFixture(authByID, "readtags-policy:"+p.ID+":allowed", p.AllowedFixture, "admit"); err != nil {
			return err
		}
		if err := requireAuthorityFixture(authByID, "readtags-policy:"+p.ID+":denied", p.DeniedFixture, "refuse"); err != nil {
			return err
		}
	}
	return nil
}
