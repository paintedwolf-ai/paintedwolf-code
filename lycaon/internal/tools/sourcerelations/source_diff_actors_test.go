package sourcerelations

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubVersionAttributionHistory struct {
	tools.SourceFileHistory
	intervals []sourceledger.AttributionInterval
}

func (s stubVersionAttributionHistory) VersionAttribution(context.Context, string, string) (sourceledger.AttributionResult, bool, error) {
	return sourceledger.AttributionResult{Intervals: s.intervals}, true, nil
}

func TestSourceDiffSharedLineAuthorIsOrderIndependent(t *testing.T) {
	user := sourceledger.AttributionInterval{StartLine: 1, EndLine: 1, Origin: api.SourceChangeOriginUser, SessionID: "s1"}
	agent := sourceledger.AttributionInterval{StartLine: 1, EndLine: 1, Origin: api.SourceChangeOriginAgent, SessionID: "s1"}
	for _, tc := range []struct {
		name      string
		intervals []sourceledger.AttributionInterval
		want      sourceledger.ActorClass
	}{
		{"user then agent produces mixed", []sourceledger.AttributionInterval{user, agent}, sourceledger.ActorMixed},
		{"agent then user produces mixed", []sourceledger.AttributionInterval{agent, user}, sourceledger.ActorMixed},
		{"same class control stays user", []sourceledger.AttributionInterval{user, user}, sourceledger.ActorUser},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binder := &rootBinder{cfg: RootConfig{
				ProjectID: "p1", SessionID: "s1",
				History: tools.SourceHistory{Files: stubVersionAttributionHistory{intervals: tc.intervals}},
			}}
			actors, err := binder.lineActors(t.Context(), "v1")
			testutil.FailErr(t, "read line actors", err)
			if actors == nil {
				t.Fatal("recorded authors were reported as unknown")
			}
			if got := actors(1); got != string(tc.want) {
				t.Fatalf("shared line actor = %q, want %q", got, tc.want)
			}
		})
	}
}
