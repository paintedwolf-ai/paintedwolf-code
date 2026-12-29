package hitl

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestLocalPortApprovalSubjectFixtureMatchesEncoder(t *testing.T) {
	t.Parallel()

	subjectFor := func(lp LocalPort) ApprovalSubject {
		return ApprovalSubject{
			Kind:  ApprovalSubjectLocalPort,
			Title: "Local port access",
			Targets: []ApprovalTarget{{
				Kind:    api.ApprovalTargetKindLocalPort,
				Label:   lp.TargetLabel(),
				Details: lp.TargetDetails(),
			}},
		}
	}

	encoded, err := json.MarshalIndent(map[string]ApprovalSubject{
		"connect":     subjectFor(LocalPort{Port: 54321, Connect: true}),
		"listen_only": subjectFor(LocalPort{Port: 54321, Listen: true}),
		"any_port":    subjectFor(LocalPort{AnyPort: true, Connect: true}),
	}, "", "  ")
	if err != nil {
		t.Fatalf("marshal local_port subjects: %v", err)
	}
	encoded = append(encoded, '\n')

	fixturePath := filepath.Join("testdata", "local_port_approval_subject.json")
	want, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read %s: %v", fixturePath, err)
	}
	if !bytes.Equal(encoded, want) {
		t.Fatalf("fixture %s drifted from LocalPort.TargetDetails encoder:\ngot:\n%s\nwant:\n%s", fixturePath, encoded, want)
	}
}
