package protectedpath

import (
	"errors"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The catalog is a protection, so a block that is missing or cannot match as
// written stops the load instead of protecting less.
func TestCredentialFileCatalogRefusesEveryDamagedBlock(t *testing.T) {
	raw, err := config.ReadEmbedded(config.CredentialFiles)
	testutil.FailErr(t, "read catalog", err)
	damaged := func(change func(map[string]any)) error {
		var doc map[string]any
		testutil.FailErr(t, "decode catalog", yaml.Unmarshal(raw, &doc))
		change(doc)
		encoded, err := yaml.Marshal(doc)
		testutil.FailErr(t, "encode catalog", err)
		_, err = parseCredentialFileCatalog(encoded)
		return err
	}
	if err := damaged(func(map[string]any) {}); err != nil {
		t.Fatalf("shipped catalog refused: %v", err)
	}
	var shipped map[string]any
	testutil.FailErr(t, "decode catalog", yaml.Unmarshal(raw, &shipped))
	for block := range shipped {
		if err := damaged(func(doc map[string]any) { delete(doc, block) }); err == nil {
			t.Errorf("catalog without %s accepted", block)
		}
		if err := damaged(func(doc map[string]any) { doc[block+"x"] = doc[block]; delete(doc, block) }); err == nil {
			t.Errorf("catalog with %s misspelt accepted", block)
		}
		if block == "version" {
			continue
		}
		for _, entry := range []string{"", " .env", ".ENV", "["} {
			if err := damaged(func(doc map[string]any) { doc[block] = append(doc[block].([]any), entry) }); err == nil {
				t.Errorf("%s: entry %q accepted", block, entry)
			}
		}
	}
	if _, err := parseCredentialFileCatalog([]byte(strings.Replace(string(raw), "version: 1", "version: 2", 1))); err == nil {
		t.Error("unknown version accepted")
	}
}

func TestCredentialFileCatalogLoadFailureStops(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("unreadable catalog did not stop the load")
		}
	}()
	mustLoadCredentialFileCatalog(func(config.Rel) ([]byte, error) { return nil, errors.New("missing") })
}
