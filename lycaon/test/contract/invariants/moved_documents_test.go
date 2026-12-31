package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestRecordedMovesTakeDocumentsAlongFailsClosed(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "recorded-moves-take-documents-along")
	tree := map[string]string{
		"lycaon/internal/sourceledger/namespace.go": "package sourceledger\n\ntype queries struct{}\n\n" +
			"func (queries) UpsertSourceHeadEntry() {}\n" +
			"func upsertSourceHead(q queries) { q.UpsertSourceHeadEntry() }\nfunc transitionDirectoryWithCache() {}\n",
		"lycaon/internal/sourceledger/moved_documents.go": "package sourceledger\n\ntype movedDocuments struct{}\n\nfunc (movedDocuments) follow() {}\n",
		"lycaon/internal/sourceledger/recording.go": "package sourceledger\n\n" +
			"func record(d movedDocuments) { transitionDirectoryWithCache(); upsertSourceHead(queries{}); d.follow() }\n",
		"lycaon/internal/sourceledger/store.go": "package sourceledger\n\nfunc trackFileTx() { upsertSourceHead(queries{}) }\n",
	}
	for name, tc := range map[string]struct {
		files map[string]string
		want  invariantstest.Outcome
		site  string
	}{
		"clean": {files: tree, want: invariantstest.Passes},
		"a record without its documents": {files: invariantstest.With(tree, map[string]string{
			"lycaon/internal/sourceledger/recording.go": "package sourceledger\n\nfunc record() { transitionDirectoryWithCache() }\n",
		}), want: invariantstest.Violates, site: "internal/sourceledger/recording.go:record"},
		"the query used elsewhere": {files: invariantstest.With(tree, map[string]string{
			"lycaon/internal/sourceledger/prepared.go": "package sourceledger\n\nfunc flush(q queries) { q.UpsertSourceHeadEntry() }\n",
		}), want: invariantstest.Violates, site: "internal/sourceledger/prepared.go:flush"},
		"stale exemption": {files: invariantstest.With(tree, map[string]string{
			"lycaon/internal/sourceledger/store.go": "package sourceledger\n",
		}), want: invariantstest.StaleExemption},
		"renamed anchor": {files: invariantstest.With(tree, map[string]string{
			"lycaon/internal/sourceledger/moved_documents.go": "package sourceledger\n\ntype movedDocuments struct{}\n\nfunc (movedDocuments) followed() {}\n",
		}), want: invariantstest.MissesAnchor},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res := invariants.Evaluate(invariantstest.Fixture(t, tc.files), rule)
			invariantstest.Expect(t, res, tc.want, 0)
			if file, _, found := strings.Cut(tc.site, ":"); found {
				invariantstest.ExpectSite(t, res.Violations, "lycaon/"+file, 3, res.Violations[0].Column, invariants.ID{Call: "check", Finding: "violation", Key: tc.site})
			}
		})
	}
}
