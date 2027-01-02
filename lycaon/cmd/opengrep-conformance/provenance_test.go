package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestHeldOutProvenanceBindsOriginalBytesAndIndependentProjects(t *testing.T) {
	source := "pass\r\n"
	untuned := false
	tuned := true
	project := projectCase{Name: "pinned", Framework: "flask", Families: []string{"rule"}, Files: map[string]string{"app.py": source},
		Provenance: &projectProvenance{Origin: "https://example.com/project", Revision: "0123456789abcdef0123456789abcdef01234567", License: "MIT", SamplingUnit: "project", Adjudicator: "reviewer", UsedForTuning: &untuned,
			SourceSHA256: map[string]string{"app.py": fmt.Sprintf("%x", sha256.Sum256([]byte(source)))}}}
	units := map[string]bool{}
	sources := map[[2]string]bool{}
	if err := validateHeldOutProject(project, units, sources); err != nil {
		t.Fatalf("valid provenance: %v", err)
	}
	if err := validateHeldOutProject(project, units, sources); err == nil {
		t.Fatal("same project was accepted twice as independent evidence")
	}
	project.Files["app.py"] = "pass\n"
	if err := validateHeldOutProject(project, map[string]bool{}, map[[2]string]bool{}); err == nil {
		t.Fatal("changed source bytes retained held-out provenance")
	}
	project.Files["app.py"] = source
	project.Provenance.UsedForTuning = nil
	if err := validateHeldOutProject(project, map[string]bool{}, map[[2]string]bool{}); err == nil {
		t.Fatal("held-out project with missing used_for_tuning was accepted")
	}
	project.Provenance.UsedForTuning = &tuned
	if err := validateHeldOutProject(project, map[string]bool{}, map[[2]string]bool{}); err == nil {
		t.Fatal("tuned project remained held out")
	}
}

func TestProjectFamiliesCannotNameUnselectedOrCoverageRules(t *testing.T) {
	bundle := []byte("rules:\n- id: rule\n  metadata:\n    cwe: [CWE-78, CWE-88]\n- id: observed\n  metadata:\n    purpose: coverage\n")
	for _, families := range [][]string{{"missing"}, {"observed"}, {"rule", "rule"}} {
		if err := validateProjectFamilies([]projectCase{{Name: "project", Families: families}}, bundle); err == nil {
			t.Fatalf("invalid family list accepted: %v", families)
		}
	}
	if err := validateProjectFamilies([]projectCase{{Name: "project", Families: []string{"rule"}, Findings: []projectFinding{{Rule: "rule"}}}}, bundle); err != nil {
		t.Fatalf("selected family rejected: %v", err)
	}
}

func TestHeldOutCorpusRequiresExplicitUsedForTuning(t *testing.T) {
	source := "pass\n"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(source)))
	missingField := fmt.Sprintf(`partition: held_out
projects:
- name: pinned
  language: python
  framework: flask
  families: [rule]
  adjudication: Constant code is safe
  provenance:
    origin: https://example.com/project
    revision: 0123456789abcdef0123456789abcdef01234567
    license: MIT
    sampling_unit: unit-1
    adjudicator: reviewer
    source_sha256:
      app.py: %s
  files:
    app.py: "pass\n"
  findings: []
`, digest)
	path := filepath.Join(t.TempDir(), "heldout-missing-flag.yaml")
	testutil.FailErr(t, "write corpus without used_for_tuning", os.WriteFile(path, []byte(missingField), 0o600))
	if _, err := loadProjects(path); err == nil {
		t.Fatal("held-out project without explicit used_for_tuning was accepted")
	}
}

func TestHeldOutCorpusRejectsDuplicateOriginAndRevision(t *testing.T) {
	source := "pass\n"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(source)))
	duplicateOriginRev := fmt.Sprintf(`partition: held_out
projects:
- name: first
  language: python
  framework: flask
  families: [rule]
  adjudication: Constant code is safe
  provenance:
    origin: https://example.com/project
    revision: 0123456789abcdef0123456789abcdef01234567
    license: MIT
    sampling_unit: unit-1
    adjudicator: reviewer
    used_for_tuning: false
    source_sha256:
      app.py: %s
  files:
    app.py: "pass\n"
  findings: []
- name: second
  language: python
  framework: flask
  families: [rule]
  adjudication: Constant code is safe
  provenance:
    origin: https://example.com/project
    revision: 0123456789abcdef0123456789abcdef01234567
    license: MIT
    sampling_unit: unit-2
    adjudicator: reviewer
    used_for_tuning: false
    source_sha256:
      app.py: %s
  files:
    app.py: "pass\n"
  findings: []
`, digest, digest)
	path := filepath.Join(t.TempDir(), "heldout-dup-origin-rev.yaml")
	testutil.FailErr(t, "write corpus with duplicate origin and revision", os.WriteFile(path, []byte(duplicateOriginRev), 0o600))
	if _, err := loadProjects(path); err == nil {
		t.Fatal("duplicate (origin, revision) under different name and sampling_unit was accepted")
	}
}
