package query

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// An in-place edit pins what it read and what it replaces, and publishes
// nothing when the text stays the same.
func TestInPlaceEditPublishesAtItsPins(t *testing.T) {
	const source = "{\"enabled\":false,\"n\":1.50}\n"
	h := newHarness(t, map[string]string{"settings.json": source})
	r := h.exec("", "yq", "-i", ".enabled = true", "settings.json")
	r.expect(t, "json edit", "", 0)
	if got := h.disk("settings.json"); got != "{\"enabled\":true,\"n\":1.50}\n" {
		t.Fatalf("json literals or layout changed: %q", got)
	}
	if r.result.EffectCertainty != toolcontract.EffectCompleted {
		t.Fatalf("published edit certainty = %+v", r.result)
	}
	pins := h.pins.pins[r.execution]
	if len(pins) != 2 || pins[0].Role != toolcontract.SourceRevision || pins[1].Role != toolcontract.DestinationRevision || pins[0].ContentSHA256 != textfile.SHA256([]byte(source)) {
		t.Fatalf("pins = %+v", pins)
	}
	unchanged := h.exec("", "yq", "-i", ".", "settings.json")
	unchanged.expect(t, "identity edit", "", 0)
	if unchanged.result.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("identity edit published: %+v", unchanged.result)
	}
}

func TestInPlaceEditKeepsCapturedDiskEncoding(t *testing.T) {
	for _, encoding := range []string{textfile.UTF8BOM, textfile.UTF16LEBOM, textfile.UTF16BEBOM} {
		raw, err := textfile.EncodeBounded("{\"x\":1}\n", encoding, textfile.LimitsForRaw(1024))
		testutil.FailErr(t, "textfile.EncodeBounded failed", err)
		h := newHarness(t, map[string]string{"encoded.json": string(raw)})
		h.exec("", "yq", "-i", ".x=2", "encoded.json").expect(t, encoding, "", 0)
		want, err := textfile.EncodeBounded("{\"x\":2}\n", encoding, textfile.LimitsForRaw(1024))
		if err != nil || h.disk("encoded.json") != string(want) {
			t.Fatalf("%s encoding changed err %v", encoding, err)
		}
	}
}
