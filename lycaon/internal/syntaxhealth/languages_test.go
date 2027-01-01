package syntaxhealth

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
)

// TestEveryLanguageReadsItsOrdinarySource holds one file of everyday source per
// language, named after its grammar. The same file with a fault at its end has
// to be reported.
func TestEveryLanguageReadsItsOrdinarySource(t *testing.T) {
	faults := map[string]string{
		"html": "<div",
		"php":  "<?php ) ?>",
	}
	entries, err := os.ReadDir("testdata/languages")
	testutil.FailErr(t, "list language sources", err)
	for _, entry := range entries {
		name := entry.Name()
		language := strings.ToLower(strings.SplitN(name, ".", 2)[0])
		t.Run(language, func(t *testing.T) {
			src, err := os.ReadFile("testdata/languages/" + name)
			testutil.FailErr(t, "read language source", err)
			if report := Analyze(t.Context(), language, name, src, tsparse.Validation); report.Status != StatusClean {
				t.Errorf("ordinary source is called faulty: %+v", report)
			}
			if language == "yaml" {
				return // a fault after the first document is lost; yaml_test.go holds the ones it reports
			}
			fault, ok := faults[language]
			if !ok {
				fault = ")]} )]}"
			}
			broken := append(bytes.Clone(src), "\n"+fault+"\n"...)
			if report := Analyze(t.Context(), language, name, broken, tsparse.Validation); report.Status != StatusBroken {
				t.Errorf("a fault at the end is not reported: %+v", report)
			}
		})
	}
}

// TestAMissingNameIsReported covers grammars whose name token is hidden: the
// parser supplies the missing token, and the fault has to stay in the tree.
func TestAMissingNameIsReported(t *testing.T) {
	for language, source := range map[string]string{
		"kotlin": "fun f() { val x = }\n",
		"julia":  "a, = b\n",
	} {
		t.Run(language, func(t *testing.T) {
			report := Analyze(t.Context(), language, "", []byte(source), tsparse.Validation)
			if report.Status != StatusBroken || len(report.Diagnostics) == 0 {
				t.Fatalf("%q is not reported: %+v", source, report)
			}
		})
	}
}
