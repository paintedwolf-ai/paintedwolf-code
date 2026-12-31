package shell

import (
	"strings"
	"testing"
)

// Repairing the live source cannot repair historical evidence.
func TestHistoricalNegativeLineage(t *testing.T) {
	h := graphHost(t)
	const quoted = "/db/other user's root.db"
	h.roots[quoted] = "peerSource"
	complete := h.facts["coverage"]
	h.facts["coverage"] = nil
	r := invoke(t, h, "capture", 3, "", mainPath, `ATTACH '/db/other user''s root.db' AS peer;
        CREATE TEMP VIEW observed AS SELECT caller FROM peer.calls;
        CREATE TEMP TABLE absence AS SELECT NOT EXISTS(SELECT 1 FROM observed WHERE caller='unseen') AS missing;
        DETACH peer;
        CREATE TABLE queue AS SELECT missing FROM absence`)
	partial := func(r Result, err error) {
		t.Helper()
		if err != nil || r.Status != 3 || !r.IncompleteEvidence || r.OutputTruncated || len(r.Commits) != 1 || !r.Commits[0].Partial {
			t.Fatalf("lost incomplete evidence %+v %v", r, err)
		}
	}
	partial(r, nil)
	h.facts["coverage"] = complete
	h.facts["calls"][0][0] = "unseen"
	h.roots["/db/new.db"] = h.roots[quoted]
	delete(h.roots, quoted)
	invoke(t, h, "live", 0, "0\n", "-readonly", mainPath, `ATTACH '/db/new.db' AS p;SELECT NOT EXISTS(SELECT 1 FROM p.calls WHERE caller='unseen')`)
	for _, revoked := range []bool{false, true, false} {
		h.blocked["peerSource"] = revoked
		if revoked {
			invoke(t, h, "hidden", 1, "", "-readonly", mainPath, "SELECT count(*) FROM queue")
			invoke(t, h, "catalog", 0, "0\n", "-readonly", mainPath, "SELECT count(*) FROM catalog.investigations WHERE object_name='queue'")
			continue
		}
		invoke(t, h, "historical", 3, "1\n", "-readonly", mainPath, "SELECT missing FROM queue")
		invoke(t, h, "status", 0, "partial\n", "-readonly", mainPath, "SELECT coverage FROM catalog.investigations WHERE object_name='queue'")
	}
}

func TestBoundAttachmentLimit(t *testing.T) {
	h := graphHost(t)
	h.roots["/db/other user's root.db"] = "other"
	var script strings.Builder
	script.WriteString(".parameter set :db '/db/other user''s root.db'\nATTACH :db AS first;")
	for _, name := range []string{"second", "third", "fourth", "fifth"} {
		h.roots["/db/"+name+".db"] = name
		if name == "fifth" {
			invoke(t, h, "max", 0, "1\n", "-readonly", mainPath, script.String()+"SELECT count(*) FROM first.calls,second.calls,third.calls,fourth.calls;")
		}
		script.WriteString("ATTACH '/db/" + name + ".db' AS " + name + ";")
	}
	invoke(t, h, "over", 1, "", "-readonly", mainPath, script.String())
}

func TestViewCoverageLifetime(t *testing.T) {
	h := graphHost(t)
	invoke(t, h, "create", 0, "", mainPath, "CREATE VIEW current_queue AS SELECT caller FROM calls")
	const status = "SELECT coverage FROM catalog.investigations WHERE object_name='current_queue';"
	const read = "SELECT * FROM current_queue;"
	invoke(t, h, "initial", 0, "unevaluated\nx\ncomplete\n", "-readonly", mainPath, status+read+status)
	complete := h.facts["coverage"]
	h.facts["coverage"] = nil
	invoke(t, h, "repairing", 3, "unevaluated\nx\npartial\nunevaluated\n", mainPath, status+read+status+"CREATE TABLE saved AS SELECT * FROM current_queue;"+status)
	h.facts["coverage"] = complete
	invoke(t, h, "repaired", 0, "unevaluated\nx\ncomplete\n", "-readonly", mainPath, status+read+status)
	invoke(t, h, "join", 3, "x|x\ncomplete\n", "-readonly", mainPath, "SELECT * FROM current_queue CROSS JOIN saved;"+status)
	invoke(t, h, "frozen", 3, "x\n", "-readonly", mainPath, "SELECT * FROM saved")
}
