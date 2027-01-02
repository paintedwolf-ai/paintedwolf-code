package contract

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/test/contract/internal/catalogfixture"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// Every name a condition of a coordinator template reads is a fact the host declares:
// a reader fact from the production vocabulary, or one of the occurrence
// values the coordinator render sites supply.
func TestCoordinatorPromptBooleanGatesRegistered(t *testing.T) {
	t.Parallel()
	root := contractcheck.RepoRoot(t)
	vocab, err := prompts.BuildReaderFactVocabulary(nil)
	contractcheck.FailErr(t, "build reader-fact vocabulary", err)
	gates, err := scanCoordinatorPongoBooleanGates(filepath.Join(root, "lycaon", "config", "packs"))
	contractcheck.FailErr(t, "scan coordinator pongo boolean gates", err)
	if gates.files == 0 || len(gates.sites) == 0 {
		t.Fatalf("scanned %d coordinator templates and %d gates; the scan selects nothing", gates.files, len(gates.sites))
	}
	var violations []string
	usedOccurrence := map[string]bool{}
	for _, site := range gates.sites {
		switch {
		case bannedCoordinatorGateNameRE.MatchString(site.gate):
			violations = append(violations, site.rel+": forbidden NL-style prompt gate "+site.gate)
		case vocab.AllowsReference(site.gate):
		case coordinatorOccurrenceGates[gateRoot(site.gate)]:
			usedOccurrence[gateRoot(site.gate)] = true
		default:
			violations = append(violations, site.rel+": undeclared coordinator boolean gate "+site.gate)
		}
	}
	for gate := range coordinatorOccurrenceGates {
		if vocab.AllowsReference(gate) {
			violations = append(violations, "coordinatorOccurrenceGates entry "+gate+" is a declared reader fact")
		}
		if !usedOccurrence[gate] {
			violations = append(violations, "coordinatorOccurrenceGates entry "+gate+" gates no coordinator template")
		}
	}
	contractcheck.FailViolations(t, "coordinator prompt gate closure violations", violations)
}

func TestTemplateConditionNamesReadsTheWholeCondition(t *testing.T) {
	t.Parallel()
	for source, want := range map[string][]string{
		`{% if first and second %}x{% endif %}`:                                                             {"first", "second"},
		`{% if first or not second %}x{% endif %}`:                                                          {"first", "second"},
		`{% if not (first and second) %}x{% endif %}`:                                                       {"first", "second"},
		`{% if first %}x{% elif second and third %}y{% else %}z{% endif %}`:                                 {"first", "second", "third"},
		`{% if first > limit and mode == "second" %}x{% endif %}`:                                           {"first", "limit", "mode"},
		`{% if "item" in first.items %}x{% endif %}`:                                                        {"first.items"},
		`{% if first|length > 1 %}{% if second %}x{% endif %}{% endif %}`:                                   {"first", "second"},
		`{% for item in list %}{% if item.ok and first %}x{% endif %}{% endfor %}{% if item %}y{% endif %}`: {"first", "item"},
		`{% set local = first %}{% if local and second %}x{% endif %}`:                                      {"second"},
		`{% for item in list %}{% if not forloop.Last %}, {% endif %}{% endfor %}{{ first }}`:               nil,
	} {
		got, err := templateConditionNames(source)
		contractcheck.FailErr(t, source, err)
		if !slices.Equal(got, want) {
			t.Errorf("%s reads %v, want %v", source, got, want)
		}
	}
	if _, err := templateConditionNames(`{% if first and %}x{% endif %}`); err == nil {
		t.Error("a condition the template grammar refuses was accepted")
	}
}

func TestKickContractTriggerClassesNotUserText(t *testing.T) {
	t.Parallel()
	reg := catalogfixture.LoadInformBindings(t)
	var violations []string
	for _, b := range reg.AllInform() {
		if b == nil || !b.IsInform() || !strings.HasPrefix(b.Render, "coordinator-") {
			continue
		}
		id := catalogfixture.BindingShortID(b.Render)
		class := strings.TrimSpace(b.Invariants.TriggerClass)
		if class == "" {
			violations = append(violations, id+": missing invariants.trigger_class")
			continue
		}
		if !allowedKickTriggerClasses[class] {
			violations = append(violations, id+": forbidden trigger_class "+class)
		}
		firesText := strings.ToLower(strings.Join(b.Invariants.FiresIn, " "))
		for _, banned := range forbiddenKickFiresInSubstrings {
			if strings.Contains(firesText, banned) {
				violations = append(violations, id+": fires_in must not reference NL intent ("+banned+")")
			}
		}
	}
	if len(violations) > 0 {
		contractcheck.FailViolations(t, "kick trigger_class Binding invariant violations", violations)
	}
}
