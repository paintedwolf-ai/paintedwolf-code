package programtest

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func loadFrozenSuite(t *testing.T) (FzfInventory, ReadtagsInventory, UpstreamOracleSuite, AcceptanceMatrix) {
	t.Helper()
	fzfInv, err := LoadFzfInventory()
	testutil.FailErr(t, "load fzf inventory", err)
	rtInv, err := LoadReadtagsInventory()
	testutil.FailErr(t, "load readtags inventory", err)
	oracles, err := LoadUpstreamOracles()
	testutil.FailErr(t, "load upstream oracles", err)
	matrix, err := LoadAcceptanceMatrix()
	testutil.FailErr(t, "load acceptance matrix", err)
	return fzfInv, rtInv, oracles, matrix
}

func cloneOraclesWithArgv(oracles UpstreamOracleSuite, id string, argv []string) UpstreamOracleSuite {
	cp := oracles
	cp.Oracles = append([]UpstreamOracleCase(nil), oracles.Oracles...)
	for i := range cp.Oracles {
		if cp.Oracles[i].ID == id {
			cp.Oracles[i].Argv = append([]string(nil), argv...)
			break
		}
	}
	return cp
}

func TestValidateInventoryCoverageRejectsSameCountSubstitutions(t *testing.T) {
	fzfInv, rtInv, oracles, matrix := loadFrozenSuite(t)

	t.Run("fzf_action_same_count_substitution", func(t *testing.T) {
		mutFzf := fzfInv
		mutFzf.Actions = append([]CompatibilityFlagEntry(nil), fzfInv.Actions...)
		mutFzf.Actions[0].Canonical = "bogus-action"
		mutFzf.Actions[0].Spellings = []string{"bogus-action"}
		mutOracles := cloneOraclesWithArgv(oracles, mutFzf.Actions[0].FixtureID, []string{"--bind", "ctrl-a:bogus-action", "-f", "crsbr"})
		if err := ValidateInventoryCoverage(mutFzf, rtInv, mutOracles, matrix); err == nil {
			t.Fatal("expected ValidateInventoryCoverage to reject same-count fzf action substitution")
		}
	})

	t.Run("fzf_action_alias_same_count_substitution", func(t *testing.T) {
		mutFzf := fzfInv
		mutFzf.Actions = append([]CompatibilityFlagEntry(nil), fzfInv.Actions...)
		idx := -1
		for i, a := range mutFzf.Actions {
			if len(a.Spellings) > 1 {
				idx = i
				break
			}
		}
		if idx < 0 {
			t.Fatal("expected at least one fzf action with an alias")
		}
		mutFzf.Actions[idx].Spellings = []string{mutFzf.Actions[idx].Canonical, "bogus-alias"}
		mutOracles := cloneOraclesWithArgv(oracles, mutFzf.Actions[idx].FixtureID, []string{
			"--bind", "ctrl-a:" + mutFzf.Actions[idx].Canonical + ",ctrl-b:bogus-alias", "-f", "crsbr",
		})
		if err := ValidateInventoryCoverage(mutFzf, rtInv, mutOracles, matrix); err == nil {
			t.Fatal("expected ValidateInventoryCoverage to reject same-count fzf action alias substitution")
		}
	})

	t.Run("fzf_flag_same_count_substitution", func(t *testing.T) {
		mutFzf := fzfInv
		mutFzf.Flags = append([]CompatibilityFlagEntry(nil), fzfInv.Flags...)
		mutFzf.Flags[0].Canonical = "--bogus-flag"
		mutFzf.Flags[0].Spellings = []string{"--bogus-flag"}
		mutOracles := cloneOraclesWithArgv(oracles, mutFzf.Flags[0].FixtureID, []string{"--bogus-flag", "-f", "crsbr"})
		if err := ValidateInventoryCoverage(mutFzf, rtInv, mutOracles, matrix); err == nil {
			t.Fatal("expected ValidateInventoryCoverage to reject same-count fzf flag substitution")
		}
	})

	t.Run("readtags_option_same_count_substitution", func(t *testing.T) {
		mutRT := rtInv
		mutRT.Options = append([]CompatibilityFlagEntry(nil), rtInv.Options...)
		mutRT.Options[0].Canonical = "--bogus-opt"
		mutRT.Options[0].Spellings = []string{"--bogus-opt"}
		mutOracles := cloneOraclesWithArgv(oracles, mutRT.Options[0].FixtureID, []string{"--bogus-opt"})
		if err := ValidateInventoryCoverage(fzfInv, mutRT, mutOracles, matrix); err == nil {
			t.Fatal("expected ValidateInventoryCoverage to reject same-count readtags option substitution")
		}
	})

	t.Run("readtags_dsl_same_count_substitution", func(t *testing.T) {
		mutRT := rtInv
		mutRT.DSLTerms = make(map[string][]ReadtagsDSLTerm, len(rtInv.DSLTerms))
		for k, v := range rtInv.DSLTerms {
			mutRT.DSLTerms[k] = append([]ReadtagsDSLTerm(nil), v...)
		}
		mutRT.DSLTerms["filter"][2].Term = "bogus-op?"
		mutOracles := cloneOraclesWithArgv(oracles, mutRT.DSLTerms["filter"][2].FixtureID, []string{"-Q", "(bogus-op? #f)", "-ne", "-l"})
		if err := ValidateInventoryCoverage(fzfInv, mutRT, mutOracles, matrix); err == nil {
			t.Fatal("expected ValidateInventoryCoverage to reject same-count readtags DSL term substitution")
		}
	})
}

func findCompatibilityEntry(t *testing.T, entries []CompatibilityFlagEntry, kind, canonical string) CompatibilityFlagEntry {
	t.Helper()
	for _, e := range entries {
		if e.Canonical == canonical {
			return e
		}
	}
	t.Fatalf("missing %s %s", kind, canonical)
	return CompatibilityFlagEntry{}
}

func findReadtagsDSLTerm(t *testing.T, rtInv ReadtagsInventory, kind, term string) ReadtagsDSLTerm {
	t.Helper()
	for _, d := range rtInv.DSLTerms[kind] {
		if d.Term == term {
			return d
		}
	}
	t.Fatalf("missing readtags DSL term %s:%s", kind, term)
	return ReadtagsDSLTerm{}
}

func TestValidateInventoryCoverageRejectsFzfSpellingsInUnrelatedData(t *testing.T) {
	fzfInv, rtInv, oracles, matrix := loadFrozenSuite(t)

	t.Run("fzf_flag_only_in_filter_value", func(t *testing.T) {
		f := findCompatibilityEntry(t, fzfInv.Flags, "fzf flag", "--exact")
		mutOracles := cloneOraclesWithArgv(oracles, f.FixtureID, []string{"-f", "--exact"})
		if err := ValidateInventoryCoverage(fzfInv, rtInv, mutOracles, matrix); err == nil {
			t.Fatal("expected rejection when fzf flag appears only as -f value")
		}
	})

	t.Run("fzf_flag_only_after_double_dash", func(t *testing.T) {
		f := findCompatibilityEntry(t, fzfInv.Flags, "fzf flag", "--exact")
		mutOracles := cloneOraclesWithArgv(oracles, f.FixtureID, []string{"-f", "x", "--", "--exact"})
		if err := ValidateInventoryCoverage(fzfInv, rtInv, mutOracles, matrix); err == nil {
			t.Fatal("expected rejection when fzf flag appears only after --")
		}
	})

	t.Run("fzf_flag_only_in_preview_wrap_sign_value", func(t *testing.T) {
		f := findCompatibilityEntry(t, fzfInv.Flags, "fzf flag", "--ansi")
		mutOracles := cloneOraclesWithArgv(oracles, f.FixtureID, []string{"--preview-wrap-sign", "--ansi", "-f", "x"})
		if err := ValidateInventoryCoverage(fzfInv, rtInv, mutOracles, matrix); err == nil {
			t.Fatal("expected rejection when --ansi appears only as --preview-wrap-sign value")
		}
	})

	t.Run("fzf_flag_only_in_toggle_sort_value", func(t *testing.T) {
		f := findCompatibilityEntry(t, fzfInv.Flags, "fzf flag", "--ansi")
		mutOracles := cloneOraclesWithArgv(oracles, f.FixtureID, []string{"--toggle-sort", "--ansi", "-f", "x"})
		if err := ValidateInventoryCoverage(fzfInv, rtInv, mutOracles, matrix); err == nil {
			t.Fatal("expected rejection when --ansi appears only as --toggle-sort value")
		}
	})

	t.Run("fzf_unknown_flag_fails_closed", func(t *testing.T) {
		f := findCompatibilityEntry(t, fzfInv.Flags, "fzf flag", "--ansi")
		mutOracles := cloneOraclesWithArgv(oracles, f.FixtureID, []string{"--unknown-option", "--ansi", "-f", "x"})
		if err := ValidateInventoryCoverage(fzfInv, rtInv, mutOracles, matrix); err == nil {
			t.Fatal("expected fail-closed rejection when argv contains an unknown fzf flag")
		}
	})

	t.Run("fzf_action_only_in_filter_query", func(t *testing.T) {
		a := findCompatibilityEntry(t, fzfInv.Actions, "fzf action", "ignore")
		mutOracles := cloneOraclesWithArgv(oracles, a.FixtureID, []string{"--bind", "ctrl-a:abort", "-f", "ignore"})
		if err := ValidateInventoryCoverage(fzfInv, rtInv, mutOracles, matrix); err == nil {
			t.Fatal("expected rejection when fzf action spelling appears only in -f query")
		}
	})

	t.Run("fzf_action_only_inside_another_action_arg", func(t *testing.T) {
		a := findCompatibilityEntry(t, fzfInv.Actions, "fzf action", "ignore")
		mutOracles := cloneOraclesWithArgv(oracles, a.FixtureID, []string{"--bind", "ctrl-a:print(ignore)", "-f", "crsbr"})
		if err := ValidateInventoryCoverage(fzfInv, rtInv, mutOracles, matrix); err == nil {
			t.Fatal("expected rejection when fzf action spelling appears only inside another action payload")
		}
	})

	t.Run("fzf_action_alias_missing_from_bind", func(t *testing.T) {
		a := findCompatibilityEntry(t, fzfInv.Actions, "fzf action", "clear-multi")
		mutOracles := cloneOraclesWithArgv(oracles, a.FixtureID, []string{"--bind", "ctrl-a:clear-multi", "-f", "clear-selection"})
		if err := ValidateInventoryCoverage(fzfInv, rtInv, mutOracles, matrix); err == nil {
			t.Fatal("expected rejection when fzf action alias appears only in -f query, not --bind")
		}
	})
}

func TestValidateInventoryCoverageRejectsReadtagsSpellingsInUnrelatedData(t *testing.T) {
	fzfInv, rtInv, oracles, matrix := loadFrozenSuite(t)

	t.Run("readtags_option_only_in_filter_value", func(t *testing.T) {
		opt := findCompatibilityEntry(t, rtInv.Options, "readtags option", "--list")
		mutOracles := cloneOraclesWithArgv(oracles, opt.FixtureID, []string{"-Q", "--list", "-D"})
		if err := ValidateInventoryCoverage(fzfInv, rtInv, mutOracles, matrix); err == nil {
			t.Fatal("expected rejection when readtags option appears only as -Q value")
		}
	})

	t.Run("readtags_option_only_after_dash_separator", func(t *testing.T) {
		opt := findCompatibilityEntry(t, rtInv.Options, "readtags option", "--list")
		mutOracles := cloneOraclesWithArgv(oracles, opt.FixtureID, []string{"-", "--list"})
		if err := ValidateInventoryCoverage(fzfInv, rtInv, mutOracles, matrix); err == nil {
			t.Fatal("expected rejection when readtags option appears only after - separator")
		}
	})

	t.Run("readtags_dsl_insensitive_regex_only_as_bare_slash_i", func(t *testing.T) {
		d := findReadtagsDSLTerm(t, rtInv, "filter", "#/PATTERN/i")
		mutOracles := cloneOraclesWithArgv(oracles, d.FixtureID, []string{"-Q", `(eq? $name "/i")`, "-ne", "-l"})
		if err := ValidateInventoryCoverage(fzfInv, rtInv, mutOracles, matrix); err == nil {
			t.Fatal("expected rejection when #/PATTERN/i appears only as bare /i in a string literal")
		}
	})

	t.Run("readtags_dsl_operator_only_in_string_literal", func(t *testing.T) {
		d := findReadtagsDSLTerm(t, rtInv, "filter", "null?")
		mutOracles := cloneOraclesWithArgv(oracles, d.FixtureID, []string{"-Q", `(eq? $name "null?")`, "-ne", "-l"})
		if err := ValidateInventoryCoverage(fzfInv, rtInv, mutOracles, matrix); err == nil {
			t.Fatal("expected rejection when readtags DSL operator appears only in a string literal")
		}
	})

	t.Run("readtags_dsl_begin_not_credited_by_begin0", func(t *testing.T) {
		d := findReadtagsDSLTerm(t, rtInv, "filter", "begin")
		mutOracles := cloneOraclesWithArgv(oracles, d.FixtureID, []string{"-Q", "(begin0 #t #t)", "-ne", "-l"})
		if err := ValidateInventoryCoverage(fzfInv, rtInv, mutOracles, matrix); err == nil {
			t.Fatal("expected rejection when begin0 is used to stand in for begin")
		}
	})

	t.Run("readtags_dsl_sorter_term_only_in_filter_option", func(t *testing.T) {
		d := findReadtagsDSLTerm(t, rtInv, "sorter", "null?")
		mutOracles := cloneOraclesWithArgv(oracles, d.FixtureID, []string{"-Q", "(null? #f)", "-ne", "-l"})
		if err := ValidateInventoryCoverage(fzfInv, rtInv, mutOracles, matrix); err == nil {
			t.Fatal("expected rejection when a sorter DSL term appears only in -Q filter")
		}
	})
}

func TestValidateInventoryCoverageRejectsGrammarMetadataMutations(t *testing.T) {
	fzfInv, rtInv, oracles, matrix := loadFrozenSuite(t)

	t.Run("fzf_inventory_arg_kind_mutation_detected", func(t *testing.T) {
		mutFzf := fzfInv
		mutFzf.Flags = append([]CompatibilityFlagEntry(nil), fzfInv.Flags...)
		for i := range mutFzf.Flags {
			if mutFzf.Flags[i].Canonical == "--preview-wrap-sign" {
				mutFzf.Flags[i].ArgKind = "none"
				break
			}
		}
		if err := ValidateInventoryCoverage(mutFzf, rtInv, oracles, matrix); err == nil {
			t.Fatal("expected rejection when fzf flag arg_kind grammar is mutated")
		}
	})

	t.Run("fzf_inventory_action_takes_arg_mutation_detected", func(t *testing.T) {
		mutFzf := fzfInv
		mutFzf.Actions = append([]CompatibilityFlagEntry(nil), fzfInv.Actions...)
		mutFzf.Actions[0].TakesArg = !mutFzf.Actions[0].TakesArg
		if err := ValidateInventoryCoverage(mutFzf, rtInv, oracles, matrix); err == nil {
			t.Fatal("expected rejection when fzf action takes_arg grammar is mutated")
		}
	})

	t.Run("readtags_inventory_arity_mutation_detected", func(t *testing.T) {
		mutRT := rtInv
		mutRT.Options = append([]CompatibilityFlagEntry(nil), rtInv.Options...)
		mutRT.Options[0].Arity = 1 - mutRT.Options[0].Arity
		if err := ValidateInventoryCoverage(fzfInv, mutRT, oracles, matrix); err == nil {
			t.Fatal("expected rejection when readtags option arity grammar is mutated")
		}
	})
}
