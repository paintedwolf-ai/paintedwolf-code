package query

import (
	"strings"
	"testing"
)

type decimalExponentCase struct {
	literal       string
	wantCanonical string
	wantDoubled   string
}

var leadingZeroExponentCases = []decimalExponentCase{
	{literal: "1e-09", wantCanonical: "1E-9", wantDoubled: "2e-09"},
	{literal: "1e-08", wantCanonical: "1E-8", wantDoubled: "2e-08"},
	{literal: "1e+09", wantCanonical: "1E+9", wantDoubled: "2000000000"},
	{literal: "1E08", wantCanonical: "1E+8", wantDoubled: "200000000"},
	{literal: "1e010", wantCanonical: "1E+10", wantDoubled: "20000000000"},
	{literal: "-2.5e-09", wantCanonical: "-2.5E-9", wantDoubled: "-5e-09"},
	{literal: "1e00", wantCanonical: "1", wantDoubled: "2"},
	{literal: "1e-05", wantCanonical: "0.00001", wantDoubled: "2e-05"},
}

func TestLeadingZeroExponentJSONInput(t *testing.T) {
	h := newHarness(t, nil)
	for _, tc := range leadingZeroExponentCases {
		t.Run(tc.literal, func(t *testing.T) {
			h.exec(tc.literal+"\n", "jq", ".").expect(t, "normal json input "+tc.literal, tc.wantCanonical+"\n", 0)
			wantStream := "[[0]," + tc.wantCanonical + "]\n[[0]]\n"
			h.exec("["+tc.literal+"]\n", "jq", "-c", "--stream", ".").expect(t, "event stream "+tc.literal, wantStream, 0)
		})
	}
}

func TestLeadingZeroExponentProgramLiteral(t *testing.T) {
	h := newHarness(t, nil)
	for _, tc := range leadingZeroExponentCases {
		t.Run(tc.literal, func(t *testing.T) {
			h.exec("", "jq", "-n", "--", tc.literal).expect(t, "program literal "+tc.literal, tc.wantCanonical+"\n", 0)
		})
	}
}

func TestLeadingZeroExponentCalculation(t *testing.T) {
	h := newHarness(t, nil)
	for _, tc := range leadingZeroExponentCases {
		t.Run(tc.literal, func(t *testing.T) {
			h.exec(tc.literal+"\n", "jq", ". * 2").expect(t, "calculation "+tc.literal, tc.wantDoubled+"\n", 0)
		})
	}
}

func TestLeadingZeroExponentJqEdit(t *testing.T) {
	for _, tc := range leadingZeroExponentCases {
		t.Run(tc.literal, func(t *testing.T) {
			h := newHarness(t, map[string]string{"settings.json": "{\"eps\":0}\n"})
			h.exec("", "jq-edit", "--path", "settings.json", "--query", ".eps = "+tc.literal).expect(t, "jq-edit "+tc.literal, "", 0)
			want := "{\"eps\":" + tc.wantCanonical + "}\n"
			if got := h.disk("settings.json"); got != want {
				t.Fatalf("jq-edit wrote %q for %s, want %q", got, tc.literal, want)
			}
		})
	}
}

func TestOverflowExponentBehavior(t *testing.T) {
	h := newHarness(t, nil)
	r := h.exec("1e99999999999999999999\n", "jq", ".")
	if r.result.Status == 0 || !strings.Contains(r.stderr, "parse error") {
		t.Fatalf("overflow json input status=%d stdout=%q stderr=%q, want parse error", r.result.Status, r.stdout, r.stderr)
	}
	h.exec("", "jq", "-n", "1e99999999999999999999").expect(t, "overflow program literal", "1.7976931348623157e+308\n", 0)
}
