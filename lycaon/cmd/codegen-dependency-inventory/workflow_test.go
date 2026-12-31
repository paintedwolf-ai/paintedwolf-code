package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"gopkg.in/yaml.v3"
)

const inventoryCheck = "codegen:dependency-inventory:check"

func TestInventoryIsMaintainedOnSchedule(t *testing.T) {
	t.Parallel()
	repo := filepath.Join("..", "..", "..")

	body, err := os.ReadFile(filepath.Join(repo, "scripts/verification-plan.json"))
	testutil.FailErr(t, "read verification plan", err)
	var plan struct {
		Groups map[string][]string `json:"groups"`
	}
	testutil.FailErr(t, "decode verification plan", json.Unmarshal(body, &plan))
	for name, members := range plan.Groups {
		if name != inventoryCheck && slices.Contains(members, inventoryCheck) {
			t.Errorf("group %s runs %s; scheduled maintenance owns the inventory", name, inventoryCheck)
		}
	}

	body, err = os.ReadFile(filepath.Join(repo, ".github/workflows/dependency-inventory.yml"))
	testutil.FailErr(t, "read maintenance workflow", err)
	var workflow struct {
		On   map[string]any `yaml:"on"`
		Jobs map[string]struct {
			If    string `yaml:"if"`
			Steps []struct {
				If  string `yaml:"if"`
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	testutil.FailErr(t, "decode maintenance workflow", yaml.Unmarshal(body, &workflow))
	if _, ok := workflow.On["schedule"]; !ok {
		t.Error("dependency-inventory.yml must run on a schedule")
	}
	isDisabled := func(cond string) bool {
		c := strings.TrimSpace(cond)
		c = strings.TrimPrefix(c, "${{")
		c = strings.TrimSuffix(c, "}}")
		return strings.EqualFold(strings.TrimSpace(c), "false")
	}
	const (
		refreshCmd = "./task codegen:dependency-inventory:upstream"
		publishCmd = "python3 -m ci_policy.maintenance"
	)
	ordered := false
	for name, job := range workflow.Jobs {
		if isDisabled(job.If) {
			continue
		}
		refreshIdx, publishIdx := -1, -1
		for i, step := range job.Steps {
			if isDisabled(step.If) {
				continue
			}
			switch strings.TrimSpace(step.Run) {
			case refreshCmd:
				if refreshIdx < 0 {
					refreshIdx = i
				}
			case publishCmd:
				if publishIdx < 0 {
					publishIdx = i
				}
			}
		}
		if refreshIdx >= 0 && publishIdx >= 0 {
			if refreshIdx >= publishIdx {
				t.Errorf("job %q runs %q (step %d) before %q (step %d)", name, publishCmd, publishIdx, refreshCmd, refreshIdx)
			}
			ordered = true
			break
		}
	}
	if !ordered {
		t.Errorf("dependency-inventory.yml must have an enabled job where %q precedes %q", refreshCmd, publishCmd)
	}

	body, err = os.ReadFile(filepath.Join(repo, "scripts/ci_policy/maintenance.py"))
	testutil.FailErr(t, "read maintenance publisher", err)
	for _, output := range []string{snapshotRel, inventoryRel, dependabotRel} {
		if !strings.Contains(string(body), "'"+output+"'") {
			t.Errorf("maintenance publisher omits generated %s", output)
		}
	}
}
