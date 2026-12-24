package shell

import (
	"bytes"
	"strings"
	"testing"
)

// A negative fact crosses SQL DETACH, TEMP, durable storage, an actor fork,
// authenticated export and import. Repairing the live source cannot repair
// historical evidence. SQL labels are independent of attachment identity.
func TestHistoricalNegativeLineage(t *testing.T) {
	h := graphHost(t)
	ctx := t.Context()
	const quoted = "/db/other user's root.db"
	const worker = "/db/worker.db"
	const imported = "/db/import.db"
	h.roots[quoted] = "peerSource"
	h.roots[worker] = "workerRoot"
	h.roots[imported] = "importRoot"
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
	from := transferOwner(h, "source", mainPath)
	to := transferOwner(h, "fork", worker)
	req := Handoff{Assignment: "worker claim", SourceRoot: "rootA", DestinationRoot: "workerRoot", Table: "queue", SourceGeneration: 1, Projection: map[string]string{"rootA": "workerRoot", "peerSource": "workerPeer"}}
	partial(CopyInvestigation(ctx, from, to, req))
	key := [32]byte{19}
	var data bytes.Buffer
	x, err := Export(ctx, transferOwner(h, "export", worker), "queue", &data, key)
	if err != nil || !x.Verified(data.Bytes(), key) {
		t.Fatalf("export verification failed: %v", err)
	}
	receive := transferOwner(h, "import", imported)
	h.blocked["workerPeer"] = true
	if result, err := Import(ctx, receive, bytes.NewReader(data.Bytes()), key, x, 0); err == nil || len(result.Commits) > 0 {
		t.Fatal("accepted revoked lineage")
	}
	h.blocked["workerPeer"] = false
	partial(Import(ctx, receive, bytes.NewReader(data.Bytes()), key, x, 0))
	for _, path := range []string{mainPath, worker, imported} {
		authority := "workerPeer"
		if path == mainPath {
			authority = "peerSource"
		}
		for _, revoked := range []bool{false, true, false} {
			h.blocked[authority] = revoked
			if revoked {
				invoke(t, h, "hidden", 1, "", "-readonly", path, "SELECT count(*) FROM queue")
				invoke(t, h, "catalog", 0, "0\n", "-readonly", path, "SELECT count(*) FROM catalog.investigations WHERE object_name='queue'")
				var blocked bytes.Buffer
				if _, err := Export(ctx, transferOwner(h, "denied", path), "queue", &blocked, key); err == nil || blocked.Len() != 0 {
					t.Fatal("export after revocation")
				}
				continue
			}
			invoke(t, h, "historical", 3, "1\n", "-readonly", path, "SELECT missing FROM queue")
			invoke(t, h, "status", 0, "partial\n", "-readonly", path, "SELECT coverage FROM catalog.investigations WHERE object_name='queue'")
		}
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
