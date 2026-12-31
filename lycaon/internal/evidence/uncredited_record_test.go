package evidence

import "testing"

func TestResolveUncreditedCitationScopingAndReach(t *testing.T) {
	const sess = "uncredited-scope-test"
	ClearUncreditedRecords(sess)
	t.Cleanup(func() { ClearUncreditedRecords(sess) })

	const citedQuery = `SELECT message_id, body FROM messages WHERE message_id = 'm2'`
	RecordUncreditedRecord(sess, UncreditedRecordEntry{
		Relation:     "messages",
		EvidenceKind: "recall",
		Reason:       "aggregated",
		RecordID:     "m2",
		Database:     `"$db/records.db"`,
		Query:        citedQuery,
		ProgramID:    "prog-4",
		Turn:         1,
	})
	BindUncreditedCommandHandle(sess, "prog-4", "command#4")

	// Bound command#4 in the same turn resolves reason and authorized cited query.
	got, ok := ResolveUncreditedCitation(sess, 1, []string{"command#4"}, func(rel, _ string) bool { return rel == "messages" })
	if !ok || got.Reason != "aggregated" || got.Relation != "messages" || got.Query != citedQuery || got.Database == "" {
		t.Fatalf("command#4 authorized: got %+v ok=%v", got, ok)
	}

	// Unauthorized recipient omits the cited query while keeping the typed reason.
	got, ok = ResolveUncreditedCitation(sess, 1, []string{"command#4"}, func(string, string) bool { return false })
	if !ok || got.Reason != "aggregated" || got.Query != "" {
		t.Fatalf("command#4 unauthorized: got %+v ok=%v", got, ok)
	}

	// Wildcard/unrelated handles MUST be omitted: another command, same-kind recall#,
	// unrelated file read#, different kind scan#, and record pin against empty RecordID.
	for _, handle := range []string{"command#999999", "recall#99", "recall#1", "read#9", "scan#2", "record:messages/m1"} {
		if got, ok := ResolveUncreditedCitation(sess, 1, []string{handle}, func(string, string) bool { return true }); ok {
			t.Fatalf("unsupported handle %q unexpectedly matched %+v", handle, got)
		}
	}

	// Later turn MUST omit earlier turn's uncredited read.
	if got, ok := ResolveUncreditedCitation(sess, 2, []string{"command#4"}, func(string, string) bool { return true }); ok {
		t.Fatalf("later turn unexpectedly matched prior turn entry: %+v", got)
	}

	// Later successful credited delivery clears the earlier uncredited read.
	RecordCreditedRecord(sess, RecordKey{Relation: "messages", RecordID: "m2"})
	if got, ok := ResolveUncreditedCitation(sess, 1, []string{"command#4"}, func(string, string) bool { return true }); ok {
		t.Fatalf("credited messages should clear prior uncredited read, got %+v", got)
	}

	// Separate rows in the same command with the SAME reason are ambiguous for
	// command#5 and must omit attribution, while exact record identity resolves.
	RecordUncreditedRecord(sess, UncreditedRecordEntry{
		Relation:     "messages",
		EvidenceKind: "recall",
		Reason:       "cut",
		RecordID:     "m1",
		ProgramID:    "prog-5",
		Turn:         2,
	})
	RecordUncreditedRecord(sess, UncreditedRecordEntry{
		Relation:     "messages",
		EvidenceKind: "recall",
		Reason:       "cut",
		RecordID:     "m2",
		ProgramID:    "prog-5",
		Turn:         2,
	})
	BindUncreditedCommandHandle(sess, "prog-5", "command#5")

	if got, ok := ResolveUncreditedCitation(sess, 2, []string{"command#5"}, func(string, string) bool { return true }); ok {
		t.Fatalf("two separate rows with same reason should be ambiguous for command#5, got %+v", got)
	}
	if got, ok := ResolveUncreditedCitation(sess, 2, []string{"record:messages/m3"}, func(string, string) bool { return true }); ok {
		t.Fatalf("unmatched exact record pin unexpectedly matched %+v", got)
	}
	got, ok = ResolveUncreditedCitation(sess, 2, []string{"record:messages/m2"}, func(string, string) bool { return true })
	if !ok || got.Reason != "cut" || got.Relation != "messages" {
		t.Fatalf("exact record pin: got %+v ok=%v", got, ok)
	}
}

func TestUncreditedRecordKeyIncludesRootID(t *testing.T) {
	const sess = "uncredited-root-key-test"
	ClearUncreditedRecords(sess)
	t.Cleanup(func() { ClearUncreditedRecords(sess) })

	for _, tc := range []struct {
		name  string
		first string
		other string
	}{
		{name: "r1_then_r2", first: "r1", other: "r2"},
		{name: "r2_then_r1", first: "r2", other: "r1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ClearUncreditedRecords(sess)
			for _, rootID := range []string{tc.first, tc.other} {
				RecordUncreditedRecord(sess, UncreditedRecordEntry{
					Relation:     "source_changes",
					EvidenceKind: "source",
					Reason:       "aggregated",
					Database:     "db-" + rootID,
					Query:        "query-" + rootID,
					RootID:       rootID,
					ProgramID:    "prog-multi",
					Turn:         1,
				})
			}
			BindUncreditedCommandHandle(sess, "prog-multi", "command#1")

			if got, ok := ResolveUncreditedCitation(sess, 1, []string{"command#1"}, func(string, string) bool { return true }); ok {
				t.Fatalf("two folders behind one handle must not offer a single query, got %+v", got)
			}

			// Crediting one folder clears only that folder's uncredited entry.
			RecordCreditedRecord(sess, RecordKey{Relation: "source_changes", RootID: tc.first, RecordID: "e-" + tc.first + "/1"})
			gotRoot := ""
			got, ok := ResolveUncreditedCitation(sess, 1, []string{"command#1"}, func(_, rootID string) bool {
				gotRoot = rootID
				return true
			})
			if !ok || got.Reason != "aggregated" || gotRoot != tc.other || got.Database != "db-"+tc.other || got.Query != "query-"+tc.other {
				t.Fatalf("after crediting %s: got %+v root=%q ok=%v, want %s", tc.first, got, gotRoot, ok, tc.other)
			}
		})
	}
}
