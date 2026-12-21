package evidence

import "testing"

func TestResolveUncreditedCitationScopingAndReach(t *testing.T) {
	const sess = "uncredited-scope-test"
	ClearUncreditedRecords(sess)
	t.Cleanup(func() { ClearUncreditedRecords(sess) })

	const directQuery = `sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages"`
	RecordUncreditedRecord(sess, UncreditedRecordEntry{
		Relation:     "messages",
		EvidenceKind: "recall",
		Reason:       "aggregated",
		DirectQuery:  directQuery,
	})

	// Matching evidence kind resolves reason and authorized direct query.
	got, ok := ResolveUncreditedCitation(sess, []string{"recall#1"}, func(string) bool { return true })
	if !ok || got.Reason != "aggregated" || got.Relation != "messages" || got.DirectQuery != directQuery {
		t.Fatalf("recall#1 authorized: got %+v ok=%v", got, ok)
	}

	// Unauthorized recipient omits the direct query while keeping the typed reason.
	got, ok = ResolveUncreditedCitation(sess, []string{"recall#1"}, func(string) bool { return false })
	if !ok || got.Reason != "aggregated" || got.DirectQuery != "" {
		t.Fatalf("recall#1 unauthorized: got %+v ok=%v", got, ok)
	}

	// Unrelated file citation or different evidence kind omits the reason.
	if got, ok := ResolveUncreditedCitation(sess, []string{"read#9"}, func(string) bool { return true }); ok {
		t.Fatalf("unrelated read#9 unexpectedly matched %+v", got)
	}
	if got, ok := ResolveUncreditedCitation(sess, []string{"scan#2"}, func(string) bool { return true }); ok {
		t.Fatalf("unrelated scan#2 unexpectedly matched %+v", got)
	}

	// Later successful credited delivery clears the earlier uncredited read.
	RecordCreditedRecord(sess, "messages", "m1")
	if got, ok := ResolveUncreditedCitation(sess, []string{"recall#1"}, func(string) bool { return true }); ok {
		t.Fatalf("credited messages should clear prior uncredited read, got %+v", got)
	}

	// Ambiguous active uncredited reads with incompatible reasons omit attribution.
	RecordUncreditedRecord(sess, UncreditedRecordEntry{
		Relation:     "messages",
		EvidenceKind: "recall",
		Reason:       "transformed",
		RecordID:     "m1",
	})
	RecordUncreditedRecord(sess, UncreditedRecordEntry{
		Relation:     "messages",
		EvidenceKind: "recall",
		Reason:       "cut",
		RecordID:     "m2",
	})
	if got, ok := ResolveUncreditedCitation(sess, []string{"recall#9"}, func(string) bool { return true }); ok {
		t.Fatalf("ambiguous reasons should omit attribution, got %+v", got)
	}
	// Exact record pin disambiguates.
	got, ok = ResolveUncreditedCitation(sess, []string{"record:messages/m2"}, func(string) bool { return true })
	if !ok || got.Reason != "cut" {
		t.Fatalf("exact record pin: got %+v ok=%v", got, ok)
	}
}
