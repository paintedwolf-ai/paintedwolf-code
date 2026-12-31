package invariants_test

import (
	"encoding/json"
	"net/mail"
	"regexp"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"github.com/paintedwolf-ai/snib"
)

const (
	linuxBundle  = "lycaon-den/src-tauri/tauri.linux.conf.json"
	actionsEmail = "41898282+github-actions[bot]@users.noreply.github.com"
	publisherKey = "bundle.publisher"
)

var publicationFamily = invariants.Family{Name: "publication", Invariants: []invariants.Invariant{
	{Name: "automation-identities", Claim: "Automation commits as the GitHub Actions account, and published files name no reserved address.", Check: checkAutomationIdentities, Anchors: []invariants.Anchor{
		invariants.File(".github/workflows/release.yml"),
		invariants.File("scripts/fuzz_plan/findings.py"),
		invariants.File("scripts/ci_policy/maintenance.py"),
	}},
	{Name: "linux-publisher-contact", Claim: "The Linux package names the published project mailbox.", Anchors: []invariants.Anchor{invariants.File(linuxBundle)}, Check: checkLinuxPublisher},
}}

var automationEmail = regexp.MustCompile(`(?i)[a-z0-9_.+%\[\]-]*@[a-z0-9-]+(?:\.[a-z0-9-]+)+`)
var placeholderDomain = regexp.MustCompile(`(?i)(^|\.)(example\.(com|org|net)|invalid|local|example|test)$`)

func checkAutomationIdentities(r *invariants.Run) {
	for _, root := range []string{".github", "scripts", "packaging"} {
		for _, file := range r.Tree(root, ".yml", ".yaml", ".sh", ".bash", ".py", ".js", ".ts", ".rb", ".toml", ".json") {
			checkPublicationFile(r, root+"/"+file.Rel, file.Text())
		}
	}
}

func checkPublicationFile(r *invariants.Run, path, text string) {
	// Isolated smoke tests use reserved domains for local Git repositories.
	publish := !strings.HasPrefix(path, "scripts/") || strings.HasPrefix(path, "scripts/fuzz_plan/") ||
		strings.HasPrefix(path, "scripts/ci_policy/") || strings.HasPrefix(path, "scripts/release")
	for i, line := range strings.Split(text, "\n") {
		for _, email := range automationEmail.FindAllString(line, -1) {
			_, domain, _ := strings.Cut(email, "@")
			badBot := strings.EqualFold(domain, "users.noreply.github.com") && (strings.HasPrefix(path, "packaging/") || email != actionsEmail)
			if badBot || (publish && placeholderDomain.MatchString(domain)) {
				r.ReportInput(snib.InputSite{File: path, Line: i + 1, Key: email}, invariants.ID{Call: "check", Finding: "violation", Key: path + ":" + email}, "use the Actions bot for GitHub commits or a project mailbox for publication")
			}
		}
	}
}

func checkLinuxPublisher(r *invariants.Run) {
	var config struct{ Bundle struct{ Publisher string } }
	r.Must(json.Unmarshal(r.Bytes(linuxBundle), &config))
	contact, err := mail.ParseAddress(config.Bundle.Publisher)
	if err != nil || contact.Address != "info@paintedwolf.ai" {
		r.ReportInput(snib.InputSite{File: linuxBundle, Key: publisherKey}, invariants.ID{Call: "check", Finding: "violation", Key: publisherKey}, "bundle.publisher must use the published project contact")
	}
}

func TestAutomationIdentityEvidence(t *testing.T) {
	rule := invariantstest.Rule(t, publicationFamily, "automation-identities")
	clean := map[string]string{
		".github/workflows/release.yml":    "env:\n  EMAIL: '" + actionsEmail + "'",
		"scripts/fuzz_plan/findings.py":    "email = '" + actionsEmail + "'",
		"scripts/ci_policy/maintenance.py": "email = '" + actionsEmail + "'",
		"packaging/package.json":           `{"author":"info@paintedwolf.ai"}`,
		"scripts/smoke.py":                 "email = 'fixture@example.invalid'",
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, clean), rule), invariantstest.Passes, 0)
	for path, tc := range map[string]struct {
		body, email string
		line        int
	}{
		".github/workflows/new.yaml":    {"env:\n  EMAIL: build@USERS.NOREPLY.GITHUB.COM", "build@USERS.NOREPLY.GITHUB.COM", 2},
		"scripts/publish.sh":            {"git config user.email '1" + actionsEmail + "'", "1" + actionsEmail, 1},
		"scripts/fuzz_plan/findings.py": {"email = 'bot@project.local'", "bot@project.local", 1},
		"packaging/package.json":        {`{"author":"` + actionsEmail + `"}`, actionsEmail, 1},
	} {
		t.Run(path, func(t *testing.T) {
			files := invariantstest.With(clean, map[string]string{path: tc.body})
			result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
			invariantstest.Expect(t, result, invariantstest.Violates, 1)
			invariantstest.ExpectSite(t, result.Violations, path, tc.line, 0, invariants.ID{Call: "check", Finding: "violation", Key: path + ":" + tc.email})
		})
	}
}

func TestLinuxPublisherEvidence(t *testing.T) {
	rule := invariantstest.Rule(t, publicationFamily, "linux-publisher-contact")
	for _, tc := range []struct {
		publisher string
		want      invariantstest.Outcome
		count     int
	}{
		{"Project <info@paintedwolf.ai>", invariantstest.Passes, 0},
		{"Project <" + actionsEmail + ">", invariantstest.Violates, 1},
		{"Project <info@paintedwolf.ai.invalid>", invariantstest.Violates, 1},
		{"info@paintedwolf.ai <other@example.org>", invariantstest.Violates, 1},
		{"", invariantstest.Violates, 1},
	} {
		t.Run(tc.publisher, func(t *testing.T) {
			files := map[string]string{linuxBundle: `{"bundle":{"publisher":"` + tc.publisher + `"}}`}
			result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
			invariantstest.Expect(t, result, tc.want, tc.count)
			if tc.want == invariantstest.Violates {
				invariantstest.ExpectSite(t, result.Violations, linuxBundle, 0, 0, invariants.ID{Call: "check", Finding: "violation", Key: publisherKey})
			}
		})
	}
}
