package projectcontrol

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestRootDependentsDigestCanonicalAndSensitiveToEveryCategory(t *testing.T) {
	base := RootDependents{
		Workers: []RootDependentWorker{
			{JobID: "job-1", SessionID: "sess-1", Status: api.WorkerStatusRunning},
		},
		Overlays: []RootDependentOverlay{
			{OverlayID: "ov-1", JobID: "job-1", SessionID: "sess-1"},
		},
		Sessions: []RootDependentSession{
			{SessionID: "sess-1", Status: api.SessionStatusBusy},
		},
		Documents: []RootDependentDocument{
			{DocumentID: "doc-1", Path: "src/main.go"},
		},
		BackgroundProcesses: []RootDependentBackgroundProcess{
			{ProjectBackgroundProcess: api.ProjectBackgroundProcess{ProcessID: "bg-1", SessionID: "sess-1", Command: "sleep 30"}},
		},
	}

	reordered := RootDependents{
		Workers: []RootDependentWorker{
			{JobID: "job-1", SessionID: "sess-1", Status: api.WorkerStatusRunning},
			{JobID: "job-1", SessionID: "sess-1", Status: api.WorkerStatusRunning},
		},
		Overlays:            append([]RootDependentOverlay(nil), base.Overlays...),
		Sessions:            append([]RootDependentSession(nil), base.Sessions...),
		Documents:           append([]RootDependentDocument(nil), base.Documents...),
		BackgroundProcesses: append([]RootDependentBackgroundProcess(nil), base.BackgroundProcesses...),
	}

	baseDigest, err := base.Digest()
	if err != nil {
		t.Fatalf("base.Digest() error: %v", err)
	}
	if baseDigest == "" {
		t.Fatal("Digest() must be non-empty")
	}
	gotReordered, err := reordered.Digest()
	if err != nil {
		t.Fatalf("reordered.Digest() error: %v", err)
	}
	if gotReordered != baseDigest {
		t.Fatalf("duplicate/reordered digest = %q, want %q", gotReordered, baseDigest)
	}
	if got := base.Details()["dependents_digest"]; got != baseDigest {
		t.Fatalf("Details()[dependents_digest] = %v, want %q", got, baseDigest)
	}

	// Replacing any single identity (even with the same count) must change the digest.
	cases := []struct {
		name   string
		mutate func(d *RootDependents)
	}{
		{
			name: "worker identity replaced",
			mutate: func(d *RootDependents) {
				d.Workers = []RootDependentWorker{{JobID: "job-2", SessionID: "sess-1", Status: api.WorkerStatusRunning}}
			},
		},
		{
			name: "overlay identity replaced",
			mutate: func(d *RootDependents) {
				d.Overlays = []RootDependentOverlay{{OverlayID: "ov-2", JobID: "job-1", SessionID: "sess-1"}}
			},
		},
		{
			name: "session identity replaced",
			mutate: func(d *RootDependents) {
				d.Sessions = []RootDependentSession{{SessionID: "sess-2", Status: api.SessionStatusBusy}}
			},
		},
		{
			name: "document identity replaced",
			mutate: func(d *RootDependents) {
				d.Documents = []RootDependentDocument{{DocumentID: "doc-2", Path: "src/main.go"}}
			},
		},
		{
			name: "background process identity replaced",
			mutate: func(d *RootDependents) {
				d.BackgroundProcesses = []RootDependentBackgroundProcess{{ProjectBackgroundProcess: api.ProjectBackgroundProcess{ProcessID: "bg-2", SessionID: "sess-1", Command: "sleep 30"}}}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mutated := base
			tc.mutate(&mutated)
			got, err := mutated.Digest()
			if err != nil {
				t.Fatalf("%s Digest() error: %v", tc.name, err)
			}
			if got == baseDigest {
				t.Fatalf("%s did not change dependents digest (%q)", tc.name, got)
			}
		})
	}
}
