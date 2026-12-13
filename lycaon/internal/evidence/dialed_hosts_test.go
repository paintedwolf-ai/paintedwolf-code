package evidence

import (
	"maps"
	"slices"
	"testing"
)

// contactDomain is every declared contact plus none and one undeclared value.
func contactDomain() []Contact {
	declared := slices.Sorted(maps.Keys(contactHandlePrefixes))
	return append([]Contact{ContactNone}, append(declared, declared[len(declared)-1]+1)...)
}

// For every contact × host form: a declared contact of a plain host records a
// handle that reads back as that contact for the normalized host; anything
// else records nothing.
func TestContactRecordRoundTrip(t *testing.T) {
	hosts := map[string]string{"Example.COM": "example.com", " example.com ": "example.com", "": "", "a b": "", "example.com/path": ""}
	for _, contact := range contactDomain() {
		_, declared := contactHandlePrefixes[contact]
		for raw, host := range hosts {
			rec, ok := ContactRecord(contact, raw)
			if ok != (declared && host != "") {
				t.Fatalf("ContactRecord(%d, %q) ok = %v", contact, raw, ok)
			}
			if !ok {
				continue
			}
			if RecordMarksUntrustedContent(rec) {
				t.Fatalf("contact %d record marks the session untrusted", contact)
			}
			again, _ := ContactRecord(contact, host)
			if rec.Handle != again.Handle {
				t.Fatalf("handles differ for one host: %q vs %q", rec.Handle, again.Handle)
			}
			got := ContactsFromLedger(Ledger{Handles: map[string]Record{rec.Handle: rec}})
			if len(got) != 1 || got[host] != contact {
				t.Fatalf("ContactsFromLedger(%q) = %v, want %s: %d", rec.Handle, got, host, contact)
			}
		}
	}
}

// For every pair of declared contacts with one host: the stronger contact
// wins, and ingested content alone is never a contact.
func TestContactsTakeTheStrongestDeclaredContact(t *testing.T) {
	declared := slices.Sorted(maps.Keys(contactHandlePrefixes))
	for _, a := range declared {
		for _, b := range declared {
			first, _ := ContactRecord(a, "host.example")
			second, _ := ContactRecord(b, "host.example")
			ev := AssembleLedger([]Record{
				{Handle: "web#1", URL: "https://ingested.example/x", SourceTool: "fetch_url"},
				first, second,
			})
			got := ContactsFromLedger(ev)
			if len(got) != 1 || got["host.example"] != max(a, b) {
				t.Fatalf("contacts for %d and %d = %v, want %d", a, b, got, max(a, b))
			}
		}
	}
}
