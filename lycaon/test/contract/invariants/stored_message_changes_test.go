package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestStoredMessagesChangeOnTheRowOfTheirTransaction(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "stored-messages-change-on-the-row-of-their-transaction")
	const path = "internal/session/store/rows.go"
	const clean = `package store
import ("database/sql"; "github.com/lycaon/lycaon/internal/db"; "github.com/lycaon/lycaon/pkg/api")
type MessageChange = func(*api.Message) (bool, error)
type Rows struct{ q db.Queries }
func (r Rows) GetMessage() api.Message { return api.Message{} }
func (r Rows) ReadMessageTx(tx *sql.Tx) api.Message { return api.Message{} }
func (r Rows) Append(msg api.Message) { r.q.InsertMessage() }
func (r Rows) Change(change MessageChange) api.Message { msg := r.ReadMessageTx(nil); r.write(msg); return msg }
func (r Rows) write(msg api.Message) { r.q.ReplaceMessage() }
`
	const bypass = `func (r Rows) Put(msg api.Message) { r.write(msg) }
func (r Rows) PutAll(msgs ...*api.Message) { r.q.ReplaceMessage() }
func (r Rows) Patch() { r.write(r.GetMessage()) }
`
	for _, control := range []struct {
		source string
		want   invariantstest.Outcome
		n      int
	}{{clean, invariantstest.Passes, 0}, {clean + bypass, invariantstest.Violates, 3}} {
		files := invariantstest.With(transcriptPackages, map[string]string{
			"lycaon/" + path: control.source,
			"lycaon/internal/session/transcript/tape.go":     "package transcript\n",
			"lycaon/internal/session/workerresults/cards.go": "package workerresults\ntype TranscriptWriter interface{ Append() }\n",
		})
		result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
		invariantstest.Expect(t, result, control.want, control.n)
		if control.want == invariantstest.Violates {
			invariantstest.ExpectSite(t, result.Violations, "lycaon/"+path, 12, 35, invariants.ID{Call: "check", Finding: "violation", Key: path + ":Rows.Patch"})
		}
	}
}
