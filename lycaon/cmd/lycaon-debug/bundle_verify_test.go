package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bundleverify"
)

type failAfterWrites struct {
	allow int
	count int
	err   error
}

func (f *failAfterWrites) Write(p []byte) (int, error) {
	f.count++
	if f.count > f.allow {
		return 0, f.err
	}
	return len(p), nil
}

func TestFinalizeBundleReportDeliveryAndExitCodes(t *testing.T) {
	clean := bundleverify.Report{
		App:        "PaintedWolf.app",
		MachOCount: 2,
	}
	withFindings := bundleverify.Report{
		App:        "PaintedWolf.app",
		MachOCount: 2,
		Findings: []bundleverify.Finding{
			{
				Code:     "TEST_ERR",
				Severity: bundleverify.SeverityError,
				Path:     "Contents/MacOS/app",
				Detail:   map[string]string{"got": "15.0", "want": "13.0"},
			},
		},
	}

	t.Run("clean plain and json succeed", func(t *testing.T) {
		var plain bytes.Buffer
		if err := finalizeBundleReport(&plain, clean, false); err != nil {
			t.Fatalf("clean plain err = %v", err)
		}
		if got := plain.String(); got != "2 Mach-O files, 0 errors, 0 warnings\n" {
			t.Fatalf("plain output = %q", got)
		}

		var structured bytes.Buffer
		if err := finalizeBundleReport(&structured, clean, true); err != nil {
			t.Fatalf("clean json err = %v", err)
		}
		var decoded bundleverify.Report
		if err := json.Unmarshal(structured.Bytes(), &decoded); err != nil {
			t.Fatalf("decode json output: %v", err)
		}
		if decoded.MachOCount != 2 {
			t.Fatalf("decoded MachOCount = %d, want 2", decoded.MachOCount)
		}
	})

	t.Run("findings exit with code 1", func(t *testing.T) {
		for _, asJSON := range []bool{false, true} {
			var out bytes.Buffer
			err := finalizeBundleReport(&out, withFindings, asJSON)
			var exitErr exitCodeError
			if !errors.As(err, &exitErr) || exitErr.code != 1 {
				t.Fatalf("asJSON=%v err = %v, want exitCodeError(1)", asJSON, err)
			}
			if !asJSON && !strings.Contains(out.String(), "TEST_ERR Contents/MacOS/app got=15.0 want=13.0") {
				t.Fatalf("plain output missing finding: %q", out.String())
			}
		}
	})

	t.Run("failed output delivery exits with code 2", func(t *testing.T) {
		writeErr := errors.New("broken pipe")
		cases := []struct {
			name   string
			report bundleverify.Report
			asJSON bool
			allow  int
		}{
			{name: "plain finding write fails", report: withFindings, asJSON: false, allow: 0},
			{name: "plain summary write fails", report: withFindings, asJSON: false, allow: 1},
			{name: "plain clean summary write fails", report: clean, asJSON: false, allow: 0},
			{name: "json write fails", report: withFindings, asJSON: true, allow: 0},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				w := &failAfterWrites{allow: tc.allow, err: writeErr}
				err := finalizeBundleReport(w, tc.report, tc.asJSON)
				var exitErr exitCodeError
				if !errors.As(err, &exitErr) || exitErr.code != 2 {
					t.Fatalf("err = %v, want exitCodeError(2)", err)
				}
				if !errors.Is(err, writeErr) {
					t.Fatalf("err = %v, want wrapped %v", err, writeErr)
				}
			})
		}
	})
}
