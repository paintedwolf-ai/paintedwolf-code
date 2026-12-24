package decide

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestHeadCatalogAdmitsOnlyDeclaredHeadsOnce(t *testing.T) {
	raw, err := config.ReadEmbedded(config.DecisionHeads)
	testutil.FailErr(t, "config.ReadEmbedded failed", err)
	if _, err := parseHeadCatalog(raw); err != nil {
		t.Fatalf("bundled catalog: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		testutil.FailErr(t, "unmarshal JSON document", err)
	}
	entries := doc["heads"].([]any)
	mutate := func(change func(map[string]any)) []byte {
		copyDoc := map[string]any{"version": doc["version"], "heads": append([]any(nil), entries...)}
		change(copyDoc)
		out, _ := json.Marshal(copyDoc)
		return out
	}
	for name, bad := range map[string][]byte{
		"repeated": mutate(func(d map[string]any) { d["heads"] = append(d["heads"].([]any), entries[0]) }),
		"unknown":  mutate(func(d map[string]any) { d["heads"] = append(d["heads"].([]any), map[string]any{"name": "other-rank"}) }),
		"version":  mutate(func(d map[string]any) { d["version"] = 2 }),
		"field":    mutate(func(d map[string]any) { d["extra"] = true }),
	} {
		if _, err := parseHeadCatalog(bad); err == nil {
			t.Fatalf("%s catalog accepted", name)
		}
	}
}
