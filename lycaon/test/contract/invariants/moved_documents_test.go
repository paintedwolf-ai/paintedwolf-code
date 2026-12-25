package invariants_test

import (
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
		"lycaon/internal/sourceledger/store.go":    "package sourceledger\n\nfunc trackFileTx() { upsertSourceHead(queries{}) }\n",
		"lycaon/internal/sourceledger/prepared.go": "package sourceledger\n\nfunc flushBufferedInserts() string { return `INSERT INTO source_head_entries (file_id) VALUES (?)` }\n",
	}
	for name, tc := range map[string]struct {
		files map[string]string
		want  invariantstest.Outcome
	}{
		"clean": {files: tree, want: invariantstest.Passes},
		"a record without its documents": {files: invariantstest.With(tree, map[string]string{
			"lycaon/internal/sourceledger/recording.go": "package sourceledger\n\nfunc record() { transitionDirectoryWithCache() }\n",
		}), want: invariantstest.Violates},
		"the query used elsewhere": {files: invariantstest.With(tree, map[string]string{
			"lycaon/internal/sourceledger/flush.go": "package sourceledger\n\nfunc flush(q queries) { q.UpsertSourceHeadEntry() }\n",
		}), want: invariantstest.Violates},
		"a follow of another type": {files: invariantstest.With(tree, map[string]string{
			"lycaon/internal/sourceledger/recording.go": "package sourceledger\n\ntype other struct{}\n\nfunc (other) follow() {}\n" +
				"func record(d other) { transitionDirectoryWithCache(); d.follow() }\n",
		}), want: invariantstest.Violates},
		"its own statement": {files: invariantstest.With(tree, map[string]string{
			"lycaon/internal/sourceledger/other.go": "package sourceledger\n\nfunc land() string { return `INSERT INTO source_head_entries (file_id) VALUES (?)` }\n",
		}), want: invariantstest.Violates},
		"stale exemption": {files: invariantstest.With(tree, map[string]string{
			"lycaon/internal/sourceledger/store.go": "package sourceledger\n",
		}), want: invariantstest.StaleExemption},
		"renamed anchor": {files: invariantstest.With(tree, map[string]string{
			"lycaon/internal/sourceledger/moved_documents.go": "package sourceledger\n\ntype movedDocuments struct{}\n\nfunc (movedDocuments) followed() {}\n",
		}), want: invariantstest.MissesAnchor},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, tc.files), rule), tc.want, 0)
		})
	}
}
