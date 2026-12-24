package oarproducers

import (
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// uncreditedHandle is the command receipt a report cites after a query whose
// output was cut before the cited row.
const uncreditedHandle = "command#1"

// citedRecordFacts resolves the citation of a record that a query read without
// earning credit, as cell's reader would be told about it.
func citedRecordFacts(sessionID string, cell AuthCell) map[string]any {
	const program = "program-1"
	evidence.RecordUncreditedRecord(sessionID, evidence.UncreditedRecordEntry{
		Relation: "messages", Reason: "cut", RecordID: "m1", Turn: 1, ProgramID: program,
		Database: recordrelations.QuotedOperand(recordrelations.DefaultNamespace, recordrelations.RecordsName),
		Query:    schema.CitedRecordRead("messages", "m1"),
	})
	defer evidence.ClearUncreditedRecords(sessionID)
	evidence.BindUncreditedCommandHandle(sessionID, program, uncreditedHandle)
	resolved, _ := evidence.ResolveUncreditedCitation(sessionID, 1, []string{uncreditedHandle}, func(relation, rootID string) bool {
		return cell.Reach.RecordRelation(relation, rootID, nil)
	})
	return resolved.Facts()
}

// putCitedRecord publishes a refused citation of handles under each code.
func putCitedRecord(gc *oar.GuardContext, facts map[string]any, codes ...policycode.Code) {
	data := map[string]any{"offender_count": 1, "offenders_omitted": 0, "offenders_sample": uncreditedHandle}
	for key, value := range facts {
		data[key] = value
	}
	for _, code := range codes {
		gc.PutRejectData(code.String(), data)
	}
}
