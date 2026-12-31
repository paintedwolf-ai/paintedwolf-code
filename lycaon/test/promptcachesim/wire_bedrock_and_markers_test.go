package promptcachesim

import (
	"testing"
)

func TestParseBedrockConverseJSONCountsImagesAndRejectsUnknownBlocks(t *testing.T) {
	profile := ResolvedProfile{
		Model:   "anthropic.claude-sonnet-4-20250514-v1:0",
		Grammar: GrammarBedrockConverse,
	}
	counter := NewFixtureCounter("fixture:len", func(s string) int {
		return len(s)
	})

	reqA := []byte(`{
		"messages": [
			{"role": "user", "content": [{"image": {"format": "png", "source": {"bytes": "AAAA"}}}]},
			{"role": "user", "content": [{"toolResult": {"toolUseId": "t1", "content": [{"image": {"format": "png", "source": {"bytes": "BBBB"}}}]}}]}
		]
	}`)
	reqB := []byte(`{
		"messages": [
			{"role": "user", "content": [{"image": {"format": "png", "source": {"bytes": "CCCC"}}}]},
			{"role": "user", "content": [{"toolResult": {"toolUseId": "t1", "content": [{"image": {"format": "png", "source": {"bytes": "DDDD"}}}]}}]}
		]
	}`)

	parsedA, err := ParseBedrockConverseJSON(reqA, profile, counter, ParseOptions{})
	if err != nil {
		t.Fatalf("ParseBedrockConverseJSON(reqA): %v", err)
	}
	parsedB, err := ParseBedrockConverseJSON(reqB, profile, counter, ParseOptions{})
	if err != nil {
		t.Fatalf("ParseBedrockConverseJSON(reqB): %v", err)
	}
	if len(parsedA.Positions) != 2 || len(parsedB.Positions) != 2 {
		t.Fatalf("positions = %d, %d; want 2 each (standalone image + toolResult)", len(parsedA.Positions), len(parsedB.Positions))
	}
	if parsedA.Positions[0].ContentHash == parsedB.Positions[0].ContentHash {
		t.Fatalf("standalone images produced identical hash %s", parsedA.Positions[0].ContentHash)
	}
	if parsedA.Positions[1].ContentHash == parsedB.Positions[1].ContentHash {
		t.Fatalf("toolResult images produced identical hash %s", parsedA.Positions[1].ContentHash)
	}

	unknown := []byte(`{"messages": [{"role": "user", "content": [{"document": {"name": "spec"}}]}]}`)
	if _, err := ParseBedrockConverseJSON(unknown, profile, counter, ParseOptions{}); err == nil {
		t.Fatal("ParseBedrockConverseJSON accepted an unknown content block without error")
	}
}

func TestCheckNoRawCacheMarkersInspectsFieldNamesNotUserText(t *testing.T) {
	parsedText := &ParsedRequest{Grammar: GrammarOllamaChat}
	rawWithUserText := []byte(`{"messages":[{"role":"user","content":"cache_control"}]}`)
	checkNoRawCacheMarkers(parsedText, rawWithUserText)
	if len(parsedText.Violations) != 0 {
		t.Fatalf("user text equal to cache_control triggered violations: %+v", parsedText.Violations)
	}

	parsedField := &ParsedRequest{Grammar: GrammarOllamaChat}
	rawWithField := []byte(`{"messages":[{"role":"user","content":"hi","cache_control":{"type":"ephemeral"}}]}`)
	checkNoRawCacheMarkers(parsedField, rawWithField)
	if len(parsedField.Violations) != 1 {
		t.Fatalf("forbidden field cache_control violations = %+v, want 1", parsedField.Violations)
	}
}

func TestCheckNoRawCacheMarkersReportsUnreadableBody(t *testing.T) {
	broken := &ParsedRequest{Grammar: GrammarOllamaChat}
	checkNoRawCacheMarkers(broken, []byte(`{"messages":[{"role":"user",`))
	if len(broken.Violations) != 1 || broken.Violations[0].Code != "unreadable_wire_body" || !broken.Violations[0].Blocking {
		t.Fatalf("broken body violations = %+v, want 1 blocking unreadable_wire_body violation", broken.Violations)
	}

	clean := &ParsedRequest{Grammar: GrammarOllamaChat}
	checkNoRawCacheMarkers(clean, []byte(`{"messages":[{"role":"user","content":"ok","count":9007199254740993}]}`))
	if len(clean.Violations) != 0 {
		t.Fatalf("clean body violations = %+v, want 0", clean.Violations)
	}
}
