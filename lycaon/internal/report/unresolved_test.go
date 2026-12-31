package report

import (
	"strings"
	"testing"
)

func TestUnresolvedFindingIsAnUnratedOpenQuestion(t *testing.T) {
	finding := ReportFinding{ID: "consent", Title: "Initial consent remains untraced", Disposition: DispositionUnresolved}
	if finding.NeedsAttention() {
		t.Fatal("unanswered question acquired a risk rating")
	}
	failedTitle := "Each step reverses independently"
	heldTitle := "The loopback API fails closed"
	input := ReportInput{
		Findings: []ReportFinding{finding},
		Claims: []ReportClaim{
			{ID: finding.ID, Title: finding.Title, Class: ClaimOpen, Status: "unresolved"},
			{ID: "rollback", Title: failedTitle, Class: ClaimFailed, Status: "refuted"},
			{ID: "api-auth", Title: heldTitle, Class: ClaimHeld, Status: "survives"},
		},
	}
	ms := testMeasurer(t)
	if got := soundBlocks(ms, input); len(got) != 0 {
		t.Fatal("unanswered question presented as examined and sound")
	}

	sections := map[string]string{}
	current := ""
	for _, b := range summaryBlocks(ms, input) {
		text := strings.TrimSpace(joinRowValues([]block{b}))
		switch text {
		case "Open questions", "Overturned by the review", "Confirmed by the review":
			current = text
			continue
		}
		if current != "" {
			sections[current] += text + "\n"
		}
	}

	for heading, want := range map[string]struct {
		present string
		absent  []string
	}{
		"Open questions":           {present: finding.Title, absent: []string{failedTitle, heldTitle}},
		"Overturned by the review": {present: failedTitle, absent: []string{finding.Title, heldTitle}},
		"Confirmed by the review":  {present: heldTitle, absent: []string{finding.Title, failedTitle}},
	} {
		body := sections[heading]
		if !strings.Contains(body, want.present) {
			t.Fatalf("section %q missing %q:\n%s", heading, want.present, body)
		}
		for _, unexpected := range want.absent {
			if strings.Contains(body, unexpected) {
				t.Fatalf("section %q unexpectedly contains %q:\n%s", heading, unexpected, body)
			}
		}
	}
	if word := dispositionWord(DispositionUnresolved); word != "Unanswered question" {
		t.Fatalf("question disposition = %q", word)
	}
}
