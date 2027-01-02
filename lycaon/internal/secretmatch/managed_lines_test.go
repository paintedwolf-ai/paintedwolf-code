package secretmatch

import (
	"encoding/base64"
	"strings"
	"testing"
	"testing/iotest"
)

// A single line of a value is hidden where it stands alone, and in base64 of a
// text around it, whole or as it streams in.
func TestALineOfAManagedValueIsHidden(t *testing.T) {
	const line = "second-PartE5f6G7"
	const secret = "-----BEGIN PRIVATE KEY-----\nfirst/PartA1b2C3+\n" + line + "\nAQAB\n-----END PRIVATE KEY-----"
	values := []HarvestedValue{managedEvidence(secret, testReference)}
	shown := []string{"+" + line, `"first\n` + line + `\nx"`, `"\u000a` + line + `"`, "q=%0A" + line + "&r=1"}
	for before := range 4 {
		shown = append(shown, "token_"+base64.StdEncoding.EncodeToString([]byte("user"[:before]+line+" after it")))
	}
	for _, text := range shown {
		encoded := base64.RawStdEncoding.EncodeToString([]byte("PartE5"))
		for name, out := range map[string]string{
			"whole":    redactedWhole(t, values, text),
			"streamed": screenManagedEcho(t, values, iotest.OneByteReader(strings.NewReader(text)), StreamPolicy{}),
		} {
			if strings.Contains(out, "PartE5f6G7") || strings.Contains(out, encoded) || out == text {
				t.Errorf("%s: a text of %d bytes still shows the line", name, len(text))
			}
		}
	}
}

// Words that a value shares with any configuration, and the headings of a key,
// stay readable. So does a longer word that holds one of its lines.
func TestOrdinaryTextIsNotALineOfAManagedValue(t *testing.T) {
	const secret = "-----BEGIN PRIVATE KEY-----\ntrue\ndata:\nhost\ndatabase\n-----END PRIVATE KEY-----"
	values := []HarvestedValue{managedEvidence(secret, testReference)}
	const text = "data: true\nhost: metadatabases\n-----BEGIN PRIVATE KEY-----\n"
	for name, out := range map[string]string{
		"whole":    redactedWhole(t, values, text),
		"streamed": screenManagedEcho(t, values, iotest.OneByteReader(strings.NewReader(text)), StreamPolicy{}),
	} {
		if out != text {
			t.Errorf("%s: %q", name, out)
		}
	}
	if out := redactedWhole(t, values, "a database"); strings.Contains(out, "database") {
		t.Errorf("the line alone is shown: %q", out)
	}
}

// What base64 makes of a short value inside a longer text is hidden too.
func TestBase64AroundAShortManagedValueIsHidden(t *testing.T) {
	for _, secret := range []string{"Kp9Tr", "Kp9Tr2"} {
		values := []HarvestedValue{managedEvidence(secret, testReference)}
		for before := range 3 {
			text := base64.StdEncoding.EncodeToString([]byte("user"[:before] + secret + "after it"))
			if out := redactedWhole(t, values, text); out == text {
				t.Errorf("%d bytes after %d others are shown", len(secret), before)
			}
		}
	}
}

func redactedWhole(t *testing.T, values []HarvestedValue, text string) string {
	t.Helper()
	out, _ := matcherWithHarvest(t, values...).ProjectLabeledWhere(t.Context(), "", text, nil)
	return out
}
