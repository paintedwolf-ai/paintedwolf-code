package modelfeed

import (
	"context"
	"testing"
	"time"
)

func TestParseDocumentRejectsNullProvidersAndModels(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"null provider", `{"openai":null}`},
		{"null provider alongside valid provider", `{"openai":{"id":"openai","models":{}},"anthropic":null}`},
		{"null model entry", `{"openai":{"id":"openai","models":{"gpt-4":null}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if doc, err := parseDocument([]byte(tc.raw), now, DefaultURL); err == nil {
				t.Fatalf("parseDocument(%s) succeeded with %+v, want error", tc.raw, doc)
			}
		})
	}

	valid, err := parseDocument([]byte(`{"openai":{"name":"OpenAI","models":{"gpt-4":{"name":"GPT-4"}}}}`), now, DefaultURL)
	if err != nil {
		t.Fatalf("valid document failed: %v", err)
	}
	if p, ok := valid.Provider("openai"); !ok || p.ID != "openai" || p.Models["gpt-4"].ID != "gpt-4" {
		t.Fatalf("unexpected parsed provider: %+v ok=%v", p, ok)
	}
}

func TestRefreshWithNullProviderPreservesCachedCatalog(t *testing.T) {
	good := []byte(`{"openai":{"id":"openai","name":"OpenAI","models":{"gpt-4":{"id":"gpt-4","name":"GPT-4"}}}}`)
	bad := []byte(`{"openai":null}`)
	payload := good

	f, err := New(Options{
		URL:      DefaultURL,
		CacheDir: t.TempDir(),
		TTL:      time.Hour,
		GetBytes: func(context.Context, string) ([]byte, error) { return payload, nil },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := f.Refresh(context.Background()); err != nil {
		t.Fatalf("initial Refresh: %v", err)
	}

	payload = bad
	if _, err := f.Refresh(context.Background()); err == nil {
		t.Fatal("Refresh accepted {\"openai\":null}, want error")
	}
	doc, err := f.Document(context.Background())
	if err != nil || doc == nil {
		t.Fatalf("Document after rejected refresh: doc=%v err=%v", doc, err)
	}
	if p, ok := doc.Provider("openai"); !ok || len(p.Models) != 1 {
		t.Fatalf("cached catalog lost openai models after rejected refresh: %+v ok=%v", p, ok)
	}
}
