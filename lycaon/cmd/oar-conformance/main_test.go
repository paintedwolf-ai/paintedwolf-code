package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
)

func TestVerifyInstalledHostBindingsPassesShippedDeclarations(t *testing.T) {
	var report bytes.Buffer
	code := verifyInstalledHostBindings(&report, func() error {
		_, err := oar.HostBindings(oar.InstalledEngineDeclaration())
		return err
	})
	if code != 0 {
		t.Fatalf("host binding verification failed on shipped declarations (exit %d):\n%s", code, report.String())
	}
	if report.Len() != 0 {
		t.Fatalf("unexpected verification output:\n%s", report.String())
	}
}

func TestVerifyInstalledHostBindingsReportsBindingErrors(t *testing.T) {
	var report bytes.Buffer
	code := verifyInstalledHostBindings(&report, func() error {
		return errors.New("unbound host fact paintedwolf.example")
	})
	if code != 1 {
		t.Fatalf("binding failure exit code = %d, want 1", code)
	}
	if !strings.Contains(report.String(), "paintedwolf.example") {
		t.Fatalf("verification output missing error detail:\n%s", report.String())
	}
}
