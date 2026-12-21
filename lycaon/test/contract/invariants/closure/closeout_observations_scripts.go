package closure

import (
	"path"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Non-test Python scripts under scripts/ must consume closeout observations
// through the typed /harness/llm/pending field rather than scraping legacy
// source_checks or execution_observations JSON from prompt injects (DV11 / Decision 691).
func harnessScriptsReadTypedCloseoutObservations(r *invariants.Run) {
	forbidden := []string{
		`"source_checks"`,
		`'source_checks'`,
		`"execution_observations"`,
		`'execution_observations'`,
		`_extract_source_checks_from_pending`,
	}
	scanned := 0
	typedReaders := 0
	for _, f := range r.Tree("scripts", ".py") {
		rel := "scripts/" + f.Rel
		base := path.Base(rel)
		if strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py") || base == "conftest.py" {
			continue
		}
		scanned++
		body := string(f.Bytes())
		if strings.Contains(body, `"closeout_observations"`) || strings.Contains(body, `'closeout_observations'`) {
			typedReaders++
		}
		for _, token := range forbidden {
			if strings.Contains(body, token) && !r.Exempt(rel+":"+token) {
				r.Report("%s references %s; read typed closeout_observations from /harness/llm/pending instead of scraping prompt injects", rel, token)
			}
		}
	}
	r.Expect(scanned, "non-test Python scripts under scripts/")
	r.Expect(typedReaders, "typed closeout_observations readers in scripts/")
}
