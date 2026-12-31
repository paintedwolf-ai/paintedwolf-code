package tooloutput

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPageCompactionWalksWholeInventory(t *testing.T) {
	const total = 226
	seen := map[string]bool{}
	for offset := 0; offset < total; {
		end := min(offset+50, total)
		groups := []map[string]any{}
		for i := offset; i < end; i++ {
			groups = append(groups, map[string]any{"id": fmt.Sprintf("group:%d", i), "description": strings.Repeat("evidence ", 1000)})
		}
		page := map[string]any{"page_contract": PageContract{"groups", "revision-1"}, "groups": groups, "offset": offset, "total_match": total}
		if end < total {
			page["next_offset"] = end
		}
		raw, err := json.Marshal(page)
		testutil.FailErr(t, "marshal page", err)
		spilled := WireSpillToolOutput(t.Context(), t.TempDir(), Screened(string(raw)), 1800, 0)
		if !spilled.RejectCode.IsZero() {
			t.Fatalf("spill rejected: %s", spilled.RejectCode)
		}
		if len(spilled.Preview) > 1800 {
			t.Fatalf("spilled preview bytes = %d, want <= 1800", len(spilled.Preview))
		}
		// A second, tighter projection must retain the same contiguous contract.
		out, fit := FitWireJSON(spilled.Preview, 1200)
		if !fit && len(spilled.Preview) > 1200 {
			t.Fatalf("FitWireJSON did not fit page at offset %d", offset)
		}
		if len(out) > 1200 {
			t.Fatalf("fitted page bytes = %d, want <= 1200", len(out))
		}
		var got struct {
			Groups       []struct{ ID string }
			Next         *int          `json:"next_offset"`
			PageContract *PageContract `json:"page_contract"`
		}
		testutil.FailErr(t, "decode delivered page", json.Unmarshal([]byte(out), &got))
		if got.PageContract == nil || got.PageContract.Collection != "groups" || got.PageContract.Revision != "revision-1" {
			t.Fatalf("page_contract lost or changed: %+v", got.PageContract)
		}
		if len(got.Groups) == 0 {
			t.Fatal("page made no progress")
		}
		for i, g := range got.Groups {
			if g.ID != fmt.Sprintf("group:%d", offset+i) || seen[g.ID] {
				t.Fatalf("skipped or repeated group at %d: %s", offset+i, g.ID)
			}
			seen[g.ID] = true
		}
		offset += len(got.Groups)
		if offset == total {
			if got.Next != nil {
				t.Fatalf("last page announced next_offset = %d, want nil", *got.Next)
			}
		} else {
			if got.Next == nil {
				t.Fatalf("missing continuation at offset %d", offset)
			}
			if *got.Next != offset {
				t.Fatalf("cursor skipped delivered page: %d != %d", *got.Next, offset)
			}
		}
	}
	if len(seen) != total {
		t.Fatalf("visited %d groups", len(seen))
	}
}
