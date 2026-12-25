package toolhost

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestPythonEffectsCountWhatIsKnown(t *testing.T) {
	t.Parallel()
	published := []pythonruntime.PublishedChange{{Operation: "write"}}
	failure := errors.New("write failed")
	for _, tc := range []struct {
		name                 string
		settlement           *pythonruntime.SettlementReport
		request              *pythonadmission.HTTPRecord
		temp                 bool
		completed, uncertain int64
	}{
		{name: "nothing"},
		{name: "published", settlement: &pythonruntime.SettlementReport{Published: published}, completed: 1},
		{name: "conflict after a file", settlement: &pythonruntime.SettlementReport{Published: published, Conflicts: []pythonruntime.RevisionConflict{{}}, PartialFailure: failure}, completed: 1},
		{name: "failed write", settlement: &pythonruntime.SettlementReport{PartialFailure: failure, Failed: []pythonruntime.FailedChange{{Reason: pythonruntime.FileChangeUnresolved}}}, uncertain: 1},
		{name: "answered request", request: &pythonadmission.HTTPRecord{Status: 200, EffectCertainty: toolcontract.EffectCompleted}, completed: 1},
		{name: "refused request", request: &pythonadmission.HTTPRecord{Error: "denied", EffectCertainty: toolcontract.EffectNone}},
		{name: "unanswered request", request: &pythonadmission.HTTPRecord{Error: "reset", EffectCertainty: toolcontract.EffectUnknown}, uncertain: 1},
		{name: "request without a certainty", request: &pythonadmission.HTTPRecord{Status: 200}, uncertain: 1},
		{name: "request with an unknown certainty", request: &pythonadmission.HTTPRecord{EffectCertainty: "later"}, uncertain: 1},
		{name: "shared temp", temp: true, completed: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp := &portablepython.ToolResponse{Settlement: tc.settlement, SharedTempChanged: tc.temp, AdmissionEvidence: pythonadmission.NewMemoryEvidenceStore()}
			if tc.request != nil {
				resp.AdmissionEvidence.RecordHTTP(*tc.request)
			}
			if completed, uncertain := pythonEffects(resp); completed != tc.completed || uncertain != tc.uncertain {
				t.Fatalf("completed %d uncertain %d, want %d and %d", completed, uncertain, tc.completed, tc.uncertain)
			}
		})
	}
}
