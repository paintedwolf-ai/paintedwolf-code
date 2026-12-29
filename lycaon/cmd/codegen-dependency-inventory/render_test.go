package main

import (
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
				Name string `yaml:"dependency-name"`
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
	if len(u.Ignore) != 2 || u.Ignore[0].Name != "held" || u.Ignore[1].Name != "pinned-major" {
		t.Errorf("ignored dependencies = %+v", u.Ignore)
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
	for _, s := range sections {
		if !strings.Contains(body, "../../dependencies/"+s.cfg.file) {
			t.Errorf("inventory lost access to section %s", s.cfg.file)
		}
		for _, r := range s.rows {
			if (r.Friction == "high" || r.Updates != "") && !strings.Contains(body, r.name) {
				t.Errorf("inventory lost upgrade constraint for %s", r.name)
			}
		}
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
