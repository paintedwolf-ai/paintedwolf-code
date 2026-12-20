package security

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/tools"
)

type fileEvidenceAdmission struct {
	project    string
	err        error
	notCurrent bool
	awaitCalls int
}

func (*fileEvidenceAdmission) Start(string) {}
func (f *fileEvidenceAdmission) Current(_ context.Context, projectID string) (bool, error) {
	f.project = projectID
	if f.err != nil {
		return false, f.err
	}
	return !f.notCurrent, nil
}
func (f *fileEvidenceAdmission) Await(_ context.Context, wait tools.CredentialWait) error {
	f.awaitCalls++
	f.project = wait.ProjectID
	return f.err
}
func (*fileEvidenceAdmission) Delivered(context.Context, tools.CredentialFileRead) error { return nil }
func (*fileEvidenceAdmission) Authored(context.Context, tools.AuthoredCredentialValues) error {
	return nil
}

func TestProviderEvidenceWaitsForFileAdmission(t *testing.T) {
	unavailable := errors.New("file capture unavailable")
	admission := &fileEvidenceAdmission{err: unavailable}
	runtime := &Runtime{CredentialFiles: admission}
	if _, err := runtime.ModelScreeningValuesForWait(t.Context(), tools.CredentialWait{ProjectID: "project", SessionID: "chat"}); !errors.Is(err, unavailable) || admission.project != "project" {
		t.Fatalf("admission=%+v error=%v", admission, err)
	}
	admission.err = nil
	if values, err := runtime.ModelScreeningValuesForWait(t.Context(), tools.CredentialWait{ProjectID: "project", SessionID: "chat"}); err != nil || len(values) != 0 {
		t.Fatalf("empty managed evidence=%v error=%v", values, err)
	}
}

func TestProviderEvidenceIfCurrentNeverCallsAwait(t *testing.T) {
	admission := &fileEvidenceAdmission{notCurrent: true}
	runtime := &Runtime{CredentialFiles: admission}
	_, current, err := runtime.ModelScreeningValuesIfCurrent(t.Context(), "project", "chat")
	if err != nil || current || admission.awaitCalls != 0 {
		t.Fatalf("not current: current=%v err=%v awaitCalls=%d", current, err, admission.awaitCalls)
	}
	admission.notCurrent = false
	values, current, err := runtime.ModelScreeningValuesIfCurrent(t.Context(), "project", "chat")
	if err != nil || !current || len(values) != 0 || admission.awaitCalls != 0 {
		t.Fatalf("current: current=%v len=%d err=%v awaitCalls=%d", current, len(values), err, admission.awaitCalls)
	}
}

func (*fileEvidenceAdmission) ForgetProject(context.Context, string) error { return nil }

func (*fileEvidenceAdmission) RetryCoverage(string) {}
