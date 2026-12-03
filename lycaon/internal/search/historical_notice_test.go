package search

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestHistoricalNoticeSearchRepairsOnlyTheHostProjection(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "store.db")
	ctx := t.Context()
	const session = "notice-search"
	const raw = "original diagnostic searchtoken"
	const part = `[{"origin":"host","trust_tier":"trusted","authority":"none","source":"output_truncated"}]`
	t.Run("seed previous index", func(t *testing.T) {
		store := testdbfixture.OpenPath(t, path)
		testdbseed.InsertSessionWithRoot(t, store, session, testdbseed.DefaultProjectID, dir)
		for i, origin := range []string{"host", "model"} {
			id := "notice-" + origin
			testdbseed.InsertSessionEntry(t, store, "entry-"+id, session, "model_output", id, int64(i+1))
			_, err := store.ExecContext(ctx, `INSERT INTO messages(id,entry_id,session_id,role,origin,authority,trust_tier,content,content_parts_json,visibility,ord,ts)
			VALUES(?,?,?,'assistant',?,'none','trusted',?,?,'transcript',?,'2026-01-01T00:00:00Z')`, id, "entry-"+id, session, origin, raw, part, i+1)
			testutil.FailErr(t, "seed canonical message", err)
			indexStoreRows(t, store, session, []IndexRow{{ID: id, MessageID: id, Source: SourceMessage, HitKind: HitKindMessage, Role: "assistant", Kind: HitKindMessage, Snippet: raw}})
		}
		_, err := store.ExecContext(ctx, `DELETE FROM store_meta WHERE key='search_host_notice_projection'`)
		testutil.FailErr(t, "seed pre-projection store", err)
	})
	store := testdbfixture.OpenPath(t, path)
	for _, flags := range []MatchFlags{{}, {CaseSensitive: true}, {Regex: true}} {
		got := runStoreQuery(t, store, "searchtoken", flags)
		if len(got) != 1 || got[0].MessageID != "notice-model" || got[0].Snippet != raw {
			t.Fatalf("raw search %+v: %+v", flags, got)
		}
		got = runStoreQuery(t, store, "confirm", flags)
		if len(got) != 1 || got[0].MessageID != "notice-host" || got[0].Snippet != api.UnconfirmedStepNotice {
			t.Fatalf("projected search %+v: %+v", flags, got)
		}
	}
	var canonical string
	testutil.FailErr(t, "read original", store.QueryRowContext(ctx, "SELECT content FROM messages WHERE id='notice-host'").Scan(&canonical))
	if canonical != raw {
		t.Fatal("modified original diagnostic")
	}
}
