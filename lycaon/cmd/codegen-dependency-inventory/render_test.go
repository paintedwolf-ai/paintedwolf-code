package main

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"gopkg.in/yaml.v3"
)

func TestDependabotSeparatesMajorsAndPreservesHolds(t *testing.T) {
	t.Parallel()
	p := &policy{Dependabot: dependabotConfig{
		Interval:     "monthly",
		CooldownDays: 7,
		Extra: []dependabotEntry{{
			Ecosystem:   "github-actions",
			Directories: []string{"/"},
			Group:       "github-actions",
			UpdateTypes: []string{"major", "minor", "patch"},
		}},
	}}
	sections := []section{{
		cfg: &sectionConfig{Manifest: &manifestConfig{
			Kind: manifestCargo, Path: "engine/Cargo.toml", DependabotGroup: "engine-dependencies",
		}},
		rows: []row{{dependency: "held", judgement: judgement{Updates: updatesHold}}},
	}, {
		cfg: &sectionConfig{Manifest: &manifestConfig{
			Kind: manifestCargo, Path: "core/Cargo.toml", DependabotGroup: "engine-dependencies",
		}},
		rows: []row{
			{dependency: "held", judgement: judgement{Updates: updatesHold}},
			{dependency: "patches-only", judgement: judgement{Updates: updatesPatchOnly}},
			{dependency: "pinned-major", judgement: judgement{Updates: updatesNoMajor}},
		},
	}}
	var document struct {
		Updates []struct {
			Ecosystem   string   `yaml:"package-ecosystem"`
			Directories []string `yaml:"directories"`
			Schedule    struct {
				Interval string `yaml:"interval"`
			} `yaml:"schedule"`
			Cooldown struct {
				DefaultDays int `yaml:"default-days"`
			} `yaml:"cooldown"`
			Groups map[string]struct {
				AppliesTo   string   `yaml:"applies-to"`
				Patterns    []string `yaml:"patterns"`
				UpdateTypes []string `yaml:"update-types"`
			} `yaml:"groups"`
			Ignore []struct {
				Name        string   `yaml:"dependency-name"`
				UpdateTypes []string `yaml:"update-types"`
			} `yaml:"ignore"`
		} `yaml:"updates"`
	}
	testutil.FailErr(t, "decode generated Dependabot config", yaml.Unmarshal(renderDependabot(p, sections), &document))
	if len(document.Updates) != 2 {
		t.Fatalf("unexpected ecosystem entries: %+v", document.Updates)
	}
	actions := document.Updates[0].Groups["github-actions"]
	if !reflect.DeepEqual(actions.UpdateTypes, []string{"major", "minor", "patch"}) {
		t.Errorf("actions group update-types = %v", actions.UpdateTypes)
	}
	u := document.Updates[1]
	if !reflect.DeepEqual(u.Directories, []string{"/engine", "/core"}) {
		t.Fatalf("coalesced directories = %v", u.Directories)
	}
	if u.Schedule.Interval != "monthly" || u.Cooldown.DefaultDays != 7 {
		t.Errorf("unexpected schedule/cooldown: %+v %+v", u.Schedule, u.Cooldown)
	}
	g := u.Groups["engine-dependencies"]
	if g.AppliesTo != "version-updates" || !reflect.DeepEqual(g.Patterns, []string{"*"}) ||
		!reflect.DeepEqual(g.UpdateTypes, []string{"minor", "patch"}) {
		t.Errorf("routine group includes unintended updates: %+v", g)
	}
	if len(u.Ignore) != 3 {
		t.Fatalf("ignored dependencies = %+v, want 3 entries", u.Ignore)
	}
	if u.Ignore[0].Name != "held" || len(u.Ignore[0].UpdateTypes) != 0 {
		t.Errorf("held ignore entry = %+v, want no update-types restriction", u.Ignore[0])
	}
	if u.Ignore[1].Name != "patches-only" || !reflect.DeepEqual(u.Ignore[1].UpdateTypes, []string{"version-update:semver-major", "version-update:semver-minor"}) {
		t.Errorf("patches-only ignore entry = %+v, want major+minor update-types", u.Ignore[1])
	}
	if u.Ignore[2].Name != "pinned-major" || !reflect.DeepEqual(u.Ignore[2].UpdateTypes, []string{"version-update:semver-major"}) {
		t.Errorf("pinned-major ignore entry = %+v, want major update-types", u.Ignore[2])
	}
}

func TestInventoryFocusesOnUpdatesAndPreservesSourceAccess(t *testing.T) {
	t.Parallel()
	p := &policy{Title: "Dependency inventory", intro: "Review priorities.", ratings: "Rating guide.", runbooks: "Release procedure."}
	sections := []section{{
		cfg: &sectionConfig{Title: "Packages", file: "sections/packages.yaml", Manifest: &manifestConfig{
			Path: "app/package.json", Lock: "app/bun.lock",
		}},
		rows: []row{
			{name: "urgent", pins: []value{{text: "1.0.0"}}, upstream: []upstreamRef{{key: "urgent"}},
				judgement: judgement{Urgency: "critical", Friction: "low"}},
			{name: "routine", judgement: judgement{Urgency: "low", Friction: "low"}},
			{name: "unrated"},
			{name: "held", dependency: "held", judgement: judgement{Updates: updatesHold, Notes: "Rebase patch first."}},
			{name: "restricted", dependency: "restricted", judgement: judgement{Updates: updatesNoMajor}},
			{name: "patches", dependency: "patches", judgement: judgement{Updates: updatesPatchOnly}},
			{name: "difficult", judgement: judgement{Urgency: "low", Friction: "high", Notes: "Verify native behavior."}},
		},
	}, {
		cfg: &sectionConfig{Title: "Tools", file: "sections/tools.yaml"},
	}, {
		cfg: &sectionConfig{Title: "Go modules", file: "sections/go.yaml", Manifest: &manifestConfig{Path: "host/go.mod"}},
	}}
	snap := snapshot{Fetched: "2026-10-07", Versions: map[string]string{"urgent": "1.1.0"}}
	body := string(renderInventory(p, sections, snap))
	for _, want := range []string{
		"**urgent** (critical): `1.0.0` → `1.1.0`", "held", "Held", "Rebase patch first.",
		"restricted", "No majors", "patches", "Patches only", "difficult", "Verify native behavior.",
		"| Packages | 7 | [Policy](../../dependencies/sections/packages.yaml)",
		"[Manifest](../../app/package.json) · [Lockfile](../../app/bun.lock)",
		"| Tools | 0 | [Policy](../../dependencies/sections/tools.yaml) | Declared pin sources in policy |",
		"[Manifest](../../host/go.mod)", "Rating guide.", "Release procedure.", "**2026-10-07**",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("inventory lost review information %q", want)
		}
	}
	for _, unwanted := range []string{"routine", "unrated", "| Members |"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("inventory repeats non-actionable detail %q", unwanted)
		}
	}
}

func TestInventoryWithoutPriorityUpdatesOrConstraints(t *testing.T) {
	t.Parallel()
	body := string(renderInventory(&policy{Title: "Inventory"}, nil, snapshot{}))
	for _, want := range []string{"None as of the snapshot.", "None declared.", "## Complete inventory sources"} {
		if !strings.Contains(body, want) {
			t.Errorf("empty inventory missing %q", want)
		}
	}
	if strings.Contains(body, "| Name |") {
		t.Error("empty inventory rendered a constraint table")
	}
}

func markdownSections(body string) map[string]string {
	sections := map[string]string{}
	var current string
	var buf strings.Builder
	for _, line := range strings.Split(body, "\n") {
		if heading, ok := strings.CutPrefix(line, "## "); ok {
			if current != "" {
				sections[current] = buf.String()
			}
			current = strings.TrimSpace(heading)
			buf.Reset()
			continue
		}
		if current != "" {
			buf.WriteString(line)
			buf.WriteByte('\n')
		}
	}
	if current != "" {
		sections[current] = buf.String()
	}
	return sections
}

func markdownTableRows(sectionBody string) [][]string {
	var rows [][]string
	inTable := false
	for _, line := range strings.Split(sectionBody, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "|") || !strings.HasSuffix(trimmed, "|") {
			if inTable {
				break
			}
			continue
		}
		parts := strings.Split(strings.Trim(trimmed, "|"), "|")
		cells := make([]string, len(parts))
		isDivider := true
		for i, p := range parts {
			cells[i] = strings.TrimSpace(p)
			if strings.Trim(cells[i], "-: ") != "" {
				isDivider = false
			}
		}
		if !inTable {
			inTable = true
			continue // skip header row
		}
		if isDivider {
			continue
		}
		rows = append(rows, cells)
	}
	return rows
}

func verifyPolicyInventoryStructure(body string, sections []section) []string {
	var problems []string
	byHeading := markdownSections(body)

	sourceRows := markdownTableRows(byHeading["Complete inventory sources"])
	sourcePolicyLinks := map[string]int{}
	for _, cells := range sourceRows {
		if len(cells) >= 3 {
			sourcePolicyLinks[cells[2]]++
		}
	}

	constraintRows := markdownTableRows(byHeading["Upgrade constraints"])
	constraintNames := map[string]int{}
	for _, cells := range constraintRows {
		if len(cells) >= 1 {
			constraintNames[cells[0]]++
		}
	}

	for _, s := range sections {
		wantLink := fmt.Sprintf("[Policy](../../dependencies/%s)", s.cfg.file)
		switch count := sourcePolicyLinks[wantLink]; {
		case count == 0:
			problems = append(problems, fmt.Sprintf("Complete inventory sources missing %s", s.cfg.file))
		case count > 1:
			problems = append(problems, fmt.Sprintf("Complete inventory sources duplicated %s (%d times)", s.cfg.file, count))
		}
		for _, r := range s.rows {
			if r.Friction == "high" || r.Updates != "" {
				switch count := constraintNames[r.name]; {
				case count == 0:
					problems = append(problems, fmt.Sprintf("Upgrade constraints missing %s", r.name))
				case count > 1:
					problems = append(problems, fmt.Sprintf("Upgrade constraints duplicated %s (%d times)", r.name, count))
				}
			}
		}
	}
	return problems
}

func TestCollectedInventoryRetainsAllPolicySections(t *testing.T) {
	t.Parallel()
	repo := filepath.Join("..", "..", "..")
	p, err := loadPolicy(filepath.Join(repo, policyDir))
	testutil.FailErr(t, "load dependency policy", err)
	sections, err := collect(repo, p)
	testutil.FailErr(t, "collect dependency inventory", err)
	snap, err := loadSnapshot(filepath.Join(repo, snapshotRel))
	testutil.FailErr(t, "load upstream snapshot", err)
	body := string(renderInventory(p, sections, snap))
	if problems := verifyPolicyInventoryStructure(body, sections); len(problems) > 0 {
		t.Fatalf("inventory structural policy check failed:\n%s", strings.Join(problems, "\n"))
	}
}

func TestPolicyInventoryStructureRejectsMissingDuplicateAndMisplacedRows(t *testing.T) {
	t.Parallel()
	sections := []section{{
		cfg: &sectionConfig{Title: "Core", file: "core.yaml"},
		rows: []row{
			{
				name:      "alpha",
				pins:      []value{{text: "1.0.0"}},
				upstream:  []upstreamRef{{key: "alpha"}},
				judgement: judgement{Friction: "high", Urgency: "high"},
			},
			{
				name:      "beta",
				pins:      []value{{text: "2.0.0"}},
				upstream:  []upstreamRef{{key: "beta"}},
				judgement: judgement{Updates: updatesHold, Urgency: "low"},
			},
		},
	}}
	snap := snapshot{Fetched: "2026-12-28", Versions: map[string]string{"alpha": "2.0.0"}}
	validBody := string(renderInventory(&policy{Title: "Inventory"}, sections, snap))
	if problems := verifyPolicyInventoryStructure(validBody, sections); len(problems) > 0 {
		t.Fatalf("valid rendered inventory reported problems: %v", problems)
	}

	// Misplaced / decoy: alpha appears in Behind upstream, but its row is removed from Upgrade constraints.
	misplaced := strings.Replace(validBody, "| alpha |", "| decoy |", 1)
	if !strings.Contains(misplaced, "**alpha**") {
		t.Fatal("fixture setup error: expected alpha decoy in Behind upstream")
	}
	if problems := verifyPolicyInventoryStructure(misplaced, sections); len(problems) == 0 {
		t.Fatal("expected missing Upgrade constraints row to fail even when alpha appears in Behind upstream")
	}

	// Missing policy source row even if filename appears in intro prose.
	missingSource := strings.Replace(validBody, "[Policy](../../dependencies/core.yaml)", "[Policy](../../dependencies/other.yaml)", 1)
	missingSource = "See ../../dependencies/core.yaml\n" + missingSource
	if problems := verifyPolicyInventoryStructure(missingSource, sections); len(problems) == 0 {
		t.Fatal("expected missing Complete inventory sources row to fail even with prose decoy")
	}

	// Duplicate constrained row inside Upgrade constraints.
	var dupLine string
	for _, line := range strings.Split(validBody, "\n") {
		if strings.HasPrefix(line, "| beta |") {
			dupLine = line
			break
		}
	}
	if dupLine == "" {
		t.Fatal("fixture setup error: beta row not found")
	}
	duplicated := strings.Replace(validBody, dupLine, dupLine+"\n"+dupLine, 1)
	if problems := verifyPolicyInventoryStructure(duplicated, sections); len(problems) == 0 {
		t.Fatal("expected duplicate Upgrade constraints row to fail")
	}
}

func TestLoadPolicyRejectsUnlistedSectionFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.FailErr(t, "mkdir sections", os.MkdirAll(filepath.Join(dir, "sections"), 0o755))
	for name, content := range map[string]string{
		"policy.yaml":          "title: Test\nsections:\n  - listed.yaml\n",
		"intro.md":             "intro\n",
		"ratings.md":           "ratings\n",
		"runbooks.md":          "runbooks\n",
		"sections/listed.yaml": "title: Listed\n",
		"sections/orphan.yaml": "title: Orphan\n",
	} {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	_, err := loadPolicy(dir)
	if err == nil || !strings.Contains(err.Error(), "sections/orphan.yaml") {
		t.Fatalf("loadPolicy err = %v, want error naming sections/orphan.yaml", err)
	}
}
