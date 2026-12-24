package secretmatch

import (
	"bytes"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestASecretIsFoundAcrossNumberedLines(t *testing.T) {
	const first, second = "harvested-first-line-value", "tail"
	matcher, err := BuildMatcher()
	testutil.FailErr(t, "build matcher", err)
	fingerprinter, err := NewFingerprinter(bytes.Repeat([]byte{1}, 32))
	testutil.FailErr(t, "build fingerprinter", err)
	matcher.SetFingerprinter(fingerprinter)
	ctx := WithScreeningValues(t.Context(), []Remembered{{Name: "key", Secret: first + "\n" + second}})
	for name, form := range map[string][3]string{
		"file lines":   {"     7: ", "\n     8: ", "\n     9: "},
		"tabs":         {"7\t", "\n8\t", "\n9\t"},
		"bars":         {"7|", "\n8|", "\n9|"},
		"JSON strings": {`{"content":"7: `, `\n8: `, `\n9: `},
	} {
		t.Run(name, func(t *testing.T) {
			text := form[0] + first + form[1] + second + form[2] + "public é end"
			got, _ := matcher.ProjectLabeledWhere(ctx, "", text, nil)
			if want := form[0] + RedactedMarker + form[1] + RedactedMarker + form[2] + "public é end"; got != want {
				t.Fatalf("got  %q\nwant %q", got, want)
			}
		})
	}
	// Numbers that do not count up are part of the text.
	text := "7: " + first + "\n9: " + second
	if got, _ := matcher.ProjectLabeledWhere(ctx, "", text, nil); !strings.HasSuffix(got, "9: "+second) {
		t.Fatalf("unrelated lines were joined: %q", got)
	}
}
