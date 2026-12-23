package secretcap

import (
	"errors"
	"testing"
)

// A first value's custody follows its origin's declaration; an undeclared
// origin is refused at put and, if reached, held by a person.
func TestFirstValueCustodyIsTheOriginDeclaration(t *testing.T) {
	for origin, props := range originProperties {
		entry := firstEntry(PutRequest{Origin: origin, Scope: ScopeProject})
		if entry.Custody != props.custody {
			t.Fatalf("%s: custody %q, declared %q", origin, entry.Custody, props.custody)
		}
	}
	if chat := firstEntry(PutRequest{Origin: OriginGenerated, Scope: ScopeChat, ChatSessionID: "c"}); chat.Custody != CustodyChat || chat.Chat != "c" {
		t.Fatalf("chat-scoped generated value: %+v", chat)
	}
	if entry := firstEntry(PutRequest{Origin: "unlisted"}); entry.Custody != CustodyPerson {
		t.Fatalf("undeclared origin custody %q", entry.Custody)
	}
	if err := validatePutProvenance(PutRequest{Origin: "unlisted"}); !errors.Is(err, ErrInvalidPut) {
		t.Fatalf("undeclared origin accepted: %v", err)
	}
}
