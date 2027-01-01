package secretcap

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

// Every screen of resolved values hides the same of a value: the whole, each
// line that tells it, and what base64 makes of either, wherever that stands.
func TestEveryEchoScreenHidesTheSame(t *testing.T) {
	const lineA, lineB = "first/PartA1b2C3+", "second PartE5f6G7"
	const value = "-----BEGIN PRIVATE KEY-----\n" + lineA + "\n" + lineB + "\nAQAB\n-----END PRIVATE KEY-----"
	r := &Resolution{values: map[string]resolvedValue{echoID: {id: echoID, value: value}, punctID: {id: punctID, value: plainEcho}}}
	var screen EchoScreen
	screen.Add(r)
	shown := []string{"grep: " + lineA + " :2", lineB, "{\"t\":\"" + lineA + "\\n" + lineB + "\"}", "q=x%0Asecond%20PartE5f6G7&r=1"}
	for before := range 4 {
		for _, part := range []string{value, lineA, lineB, plainEcho} {
			for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawURLEncoding} {
				encoded := encoding.EncodeToString([]byte("user"[:before] + part + "\nafter it"))
				for _, glued := range []string{"", "/", "token_", "https://example.test/api/v1/", "abcde"} {
					shown = append(shown, glued+encoded+" end")
				}
			}
		}
	}
	for _, text := range shown {
		want := r.ReferenceEchoes(text)
		streamed := readEcho(t, &screen, strings.NewReader(text))
		located, refs := screen.ReviewURL(text)
		if streamed != want || screen.ReferenceEchoes(text) != want || located != want {
			t.Errorf("the screens differ for a text of %d bytes", len(text))
		}
		if len(refs) != 1 {
			t.Errorf("a refused address names %d secrets, want 1", len(refs))
		}
		for _, part := range []string{"PartA1b2C3", "PartE5f6G7", plainEcho} {
			if outputHoldsEcho(want, part) {
				t.Errorf("a text of %d bytes still shows a part of the value", len(text))
			}
		}
	}
}

// What a value has in common with other texts hides nothing of them, and
// nothing in a reference changes.
func TestOrdinaryTextIsNotHiddenAsALine(t *testing.T) {
	const value = "-----BEGIN PRIVATE KEY-----\ntrue\ndata:\nhost\ndatabase\npaintedwolf\n-----END PRIVATE KEY-----"
	r := &Resolution{values: map[string]resolvedValue{echoID: {id: echoID, value: value}, punctID: {id: punctID, value: "secret"}}}
	var screen EchoScreen
	screen.Add(r)
	other := secretmatch.ReferenceToken("018ff2db-85f7-7f31-8da2-b9e81cd1a150")
	text := "data: true\nhost: metadatabases\n-----BEGIN PRIVATE KEY-----\n" + other + " "
	// Alone, a line of eight characters is hidden.
	for shown, want := range map[string]string{text: text, text + "paintedwolf": text + executionRedaction} {
		if got := r.ReferenceEchoes(shown); got != want {
			t.Errorf("the text became %q", got)
		}
		if got := readEcho(t, &screen, strings.NewReader(shown)); got != want {
			t.Errorf("the stream became %q", got)
		}
	}
}
