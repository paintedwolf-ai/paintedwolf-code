package spawn

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestCharterRowsMapsPrimaryAndSupplement(t *testing.T) {
	if rows := CharterRows(api.WorkerTaskCharter{}); len(rows) != 0 {
		t.Fatalf("empty charter rows = %+v, want empty", rows)
	}
	primary := api.WorkerTaskCharter{
		Goal:          "primary",
		KnownFacts:    []string{"f1"},
		Constraints:   []string{"c1"},
		DoneWhen:      []string{"d1"},
		ContextRefs:   []string{"r1"},
		SharedContext: "ctx",
	}
	rows := CharterRows(primary)
	if len(rows) != 1 || rows[0]["goal"] != "primary" || rows[0]["supplement"] != false {
		t.Fatalf("primary rows = %+v", rows)
	}
	primary.Supplement = &api.WorkerTaskCharter{Goal: "extra", DoneWhen: []string{"d2"}}
	rows = CharterRows(primary)
	if len(rows) != 2 || rows[1]["goal"] != "extra" || rows[1]["supplement"] != true {
		t.Fatalf("primary+supplement rows = %+v", rows)
	}
	if field, count, over := CharterListTooLong(primary); over || field != "" || count != 0 {
		t.Fatalf("CharterListTooLong(valid) = (%q, %d, %v)", field, count, over)
	}
	overItems := make([]string, MaxTaskCharterItems+1)
	if field, count, over := CharterListTooLong(api.WorkerTaskCharter{Goal: "g", Constraints: overItems}); !over || field != "constraints" || count != MaxTaskCharterItems+1 {
		t.Fatalf("CharterListTooLong(primary) = (%q, %d, %v)", field, count, over)
	}
	withOverSupp := api.WorkerTaskCharter{Goal: "g", Supplement: &api.WorkerTaskCharter{Goal: "s", KnownFacts: overItems}}
	if field, count, over := CharterListTooLong(withOverSupp); !over || field != "known_facts" || count != MaxTaskCharterItems+1 {
		t.Fatalf("CharterListTooLong(supplement) = (%q, %d, %v)", field, count, over)
	}
}
