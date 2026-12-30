package releasecontract

import (
	"strings"
	"testing"
)

func TestDecodeStrictUniqueJSON_RejectsDuplicatesAndPreservesValidForms(t *testing.T) {
	base := func(toolsBody string) []byte {
		return []byte(`{
			"format_version": 2,
			"content_contracts": {
				"paintedwolf.a": {"version": 1, "summary": "Contract A"},
				"paintedwolf.b": {"version": 1, "summary": "Contract B"}
			},
			"vocabularies": {
				"host_facts": {},
				"tools": {` + toolsBody + `},
				"workflow_terms": {},
				"anchors": {},
				"themes": {},
				"theme_keys": {},
				"virtual_roots": {}
			}
		}`)
	}

	t.Run("accepts sibling objects with shared field names and distinct old names sharing a successor", func(t *testing.T) {
		raw := base(`"delegate_status": ["pack_board"], "handoff_health": ["pack_board"]`)
		got, err := parseRetirements(raw)
		if err != nil {
			t.Fatalf("parseRetirements unexpected error: %v", err)
		}
		if len(got.Vocabularies["tools"]) != 2 {
			t.Fatalf("expected 2 tool retirements, got %d", len(got.Vocabularies["tools"]))
		}
	})

	t.Run("rejects duplicate key in same object", func(t *testing.T) {
		raw := base(`"delegate_dispatch": ["read"], "delegate_dispatch": ["task"]`)
		_, err := parseRetirements(raw)
		if err == nil || !strings.Contains(err.Error(), "delegate_dispatch") {
			t.Fatalf("expected duplicate key error for delegate_dispatch, got %v", err)
		}
	})

	t.Run("rejects equivalent escaped duplicate key in same object", func(t *testing.T) {
		raw := base(`"delegate_dispatch": ["read"], "\u0064elegate_dispatch": ["task"]`)
		_, err := parseRetirements(raw)
		if err == nil || !strings.Contains(err.Error(), "delegate_dispatch") {
			t.Fatalf("expected duplicate key error for escaped delegate_dispatch, got %v", err)
		}
	})

	t.Run("rejects nested duplicate key inside content contract object", func(t *testing.T) {
		raw := []byte(`{
			"format_version": 2,
			"content_contracts": {
				"paintedwolf.a": {"version": 1, "version": 2, "summary": "dup"}
			},
			"vocabularies": {
				"host_facts": {}, "tools": {}, "workflow_terms": {},
				"anchors": {}, "themes": {}, "theme_keys": {}, "virtual_roots": {}
			}
		}`)
		_, err := parseRetirements(raw)
		if err == nil || !strings.Contains(err.Error(), "version") {
			t.Fatalf("expected nested duplicate key error for version, got %v", err)
		}
	})

	t.Run("preserves unknown field rejection and trailing token rejection", func(t *testing.T) {
		unknown := []byte(`{"format_version": 2, "extra": true, "vocabularies": {}}`)
		if _, err := parseRetirements(unknown); err == nil {
			t.Fatal("expected unknown field to be rejected")
		}
		trailing := append(base(`"delegate_dispatch": ["task"]`), []byte(` {"trailing":true}`)...)
		if _, err := parseRetirements(trailing); err == nil {
			t.Fatal("expected trailing JSON document to be rejected")
		}
	})
}
