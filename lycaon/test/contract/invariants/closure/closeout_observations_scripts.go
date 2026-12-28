package closure

import (
	"go/types"
	"path"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/odvcencio/gotreesitter"
)

// Non-test Python scripts under scripts/ must consume closeout observations
// through the typed /harness/llm/pending field declared on harnessPendingDTO
// rather than scraping legacy source_checks or execution_observations JSON
// from prompt injects.
func harnessScriptsReadTypedCloseoutObservations(r *invariants.Run) {
	apiPkg := r.TypedPackage("internal/api")
	dtoObj := apiPkg.Types.Scope().Lookup("harnessPendingDTO")
	if dtoObj == nil {
		r.Report(invariants.ID{Call: "check", Finding: "violation"}, "internal/api.harnessPendingDTO not found")
		return
	}
	st, ok := dtoObj.Type().Underlying().(*types.Struct)
	if !ok {
		r.Report(invariants.ID{Call: "check", Finding: "violation"}, "internal/api.harnessPendingDTO is not a struct")
		return
	}
	typedJSONField := ""
	for i := range st.NumFields() {
		if st.Field(i).Name() == "CloseoutObservations" {
			tag := st.Tag(i)
			if start := strings.Index(tag, `json:"`); start >= 0 {
				rest := tag[start+len(`json:"`):]
				if end := strings.IndexAny(rest, `,"`); end > 0 {
					typedJSONField = rest[:end]
				}
			}
			break
		}
	}
	if typedJSONField == "" {
		r.Report(invariants.ID{Call: "check", Finding: "violation"}, "internal/api.harnessPendingDTO is missing CloseoutObservations json field")
		return
	}

	forbiddenStrings := map[string]bool{
		"source_checks":          true,
		"execution_observations": true,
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
		src := f.Bytes()
		tree, lang, err := invariants.ParseTreeSitter("python", src)
		if err != nil {
			r.Fatalf("parse %s: %v", rel, err)
		}
		fileHasTypedReader := false
		var walk func(*gotreesitter.Node)
		walk = func(n *gotreesitter.Node) {
			if n == nil {
				return
			}
			switch n.Type(lang) {
			case "identifier":
				if key := rel + ":_extract_source_checks_from_pending"; n.Text(src) == "_extract_source_checks_from_pending" && !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: key}) {
					r.ReportInput(invariants.InputSite{File: rel, Key: key}, invariants.ID{Call: "check", Finding: "violation", Key: key}, "%s references _extract_source_checks_from_pending; read typed %s from /harness/llm/pending", rel, typedJSONField)
				}
			case "string":
				lit := unquotePythonString(n.Text(src))
				if lit == typedJSONField {
					fileHasTypedReader = true
				}
				if key := rel + ":" + lit; forbiddenStrings[lit] && !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: key}) {
					r.ReportInput(invariants.InputSite{File: rel, Key: key}, invariants.ID{Call: "check", Finding: "violation", Key: key}, "%s references legacy inject key %q; read typed %s from /harness/llm/pending", rel, lit, typedJSONField)
				}
			}
			for i := 0; i < n.NamedChildCount(); i++ {
				walk(n.NamedChild(i))
			}
		}
		walk(tree.RootNode())
		tree.Release()
		if fileHasTypedReader {
			typedReaders++
		}
	}
	r.Expect(scanned, "non-test Python scripts under scripts/")
	r.Expect(typedReaders, "typed closeout_observations readers in scripts/")
}

func unquotePythonString(raw string) string {
	s := strings.TrimLeft(raw, "rRbBuUfF")
	if len(s) >= 6 && (strings.HasPrefix(s, `"""`) && strings.HasSuffix(s, `"""`) || strings.HasPrefix(s, `'''`) && strings.HasSuffix(s, `'''`)) {
		return s[3 : len(s)-3]
	}
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return s[1 : len(s)-1]
	}
	if unquoted, err := strconv.Unquote(s); err == nil {
		return unquoted
	}
	return ""
}
