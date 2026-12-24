package secretcap

import (
	"encoding/json"
	"fmt"

	"github.com/lycaon/lycaon/internal/credentialstore"
)

var errUnreadableValue = fmt.Errorf("%w: its stored form is unreadable", ErrValueMissing)

// Custody says who supplied a protected value's bytes, and so what a release
// of them requires. It is recorded inside the encrypted vault entry when the
// bytes enter and never derived from metadata, because a process that can
// rewrite the metadata store must not be able to relabel a value.
type Custody string

const (
	// CustodyPerson: a person handed the bytes to the vault, and the vault may
	// hold the only copy. Every release needs that person's presence.
	CustodyPerson Custody = "person"
	// CustodyFile: a person marked bytes that already sit in a project file,
	// which governs them.
	CustodyFile Custody = "file"
	// CustodyChat: the host generated the bytes for one chat, which alone has
	// held them. The entry names that chat.
	CustodyChat Custody = "chat"
	// CustodyHost: the host generated or captured the bytes for the agent's
	// work beyond one chat.
	CustodyHost Custody = "host"
)

// Held reports whether releasing the value requires presence.
func (c Custody) Held() bool { return c == CustodyPerson }

// originProperty declares what a capability origin implies.
type originProperty struct {
	// custody governs the first value. An undeclared origin is held by a
	// person, the narrowest release.
	custody Custody
	// agentAuthored origins are created without naming a person.
	agentAuthored bool
	// hostMaintained values reach services only through the host, which keeps
	// them from service responses; a person may revoke but not replace them.
	hostMaintained bool
}

var originProperties = map[string]originProperty{
	OriginGenerated:       {custody: CustodyHost, agentAuthored: true},
	OriginAskUserResponse: {custody: CustodyPerson},
	OriginDetected:        {custody: CustodyPerson, agentAuthored: true},
	OriginFileMarked:      {custody: CustodyFile},
	OriginComposerMarked:  {custody: CustodyPerson},
	OriginSettingsEntered: {custody: CustodyPerson},
	OriginCookieJar:       {custody: CustodyHost, agentAuthored: true, hostMaintained: true},
	OriginTokenJar:        {custody: CustodyHost, agentAuthored: true, hostMaintained: true},
}

// firstEntry is the vault entry for a capability's first value.
func firstEntry(req PutRequest) protectedValue {
	entry := protectedValue{Value: req.Value, Custody: CustodyPerson}
	if origin, ok := originProperties[req.Origin]; ok {
		entry.Custody = origin.custody
	}
	if entry.Custody == CustodyHost && req.Origin == OriginGenerated && req.Scope == ScopeChat {
		entry.Custody, entry.Chat = CustodyChat, req.ChatSessionID
	}
	return entry
}

// GeneratedFor reports whether the host generated these bytes for chat.
func (p protectedValue) GeneratedFor(chat string) bool {
	return p.Custody == CustodyChat && p.Chat != "" && p.Chat == chat
}

const protectedValueFormat = 1

// protectedValue is one vault entry: the bytes and who supplied them.
type protectedValue struct {
	Format  int     `json:"format"`
	Custody Custody `json:"custody"`
	// Chat names the chat a chat-custody value was generated for.
	Chat  string `json:"chat,omitempty"`
	Value string `json:"value"`
}

// ValueStore provides protected version storage for managed capabilities.
type ValueStore interface {
	Get(string) (credentialstore.SecretValue, bool)
	Set(string, string) error
	Delete(string) error
	IDs() []string
}

// vaultValues stores protected values in the managed-secret vault namespace,
// keyed by version id.
type vaultValues struct {
	store ValueStore
}

func (v vaultValues) put(versionID string, entry protectedValue) error {
	entry.Format = protectedValueFormat
	if entry.Custody != CustodyChat {
		entry.Chat = ""
	}
	encoded, err := json.Marshal(entry) // #nosec G117 -- age encrypts the vault document.
	if err != nil {
		return fmt.Errorf("encode protected value: %w", err)
	}
	return v.store.Set(versionID, string(encoded))
}

// get returns a well-formed entry.
func (v vaultValues) get(versionID string) (protectedValue, bool) {
	entry, held, err := v.read(versionID)
	return entry, held && err == nil
}

// read tells bytes that are gone from bytes of an unknown shape, which are
// refused without modification.
func (v vaultValues) read(versionID string) (protectedValue, bool, error) {
	raw, ok := v.store.Get(versionID)
	if !ok {
		return protectedValue{}, false, nil
	}
	var entry protectedValue
	if err := json.Unmarshal([]byte(raw.Value()), &entry); err != nil {
		return protectedValue{}, true, errUnreadableValue
	}
	switch {
	case entry.Format != protectedValueFormat, entry.Value == "":
		return protectedValue{}, true, errUnreadableValue
	case entry.Custody != CustodyPerson && entry.Custody != CustodyFile && entry.Custody != CustodyChat && entry.Custody != CustodyHost:
		return protectedValue{}, true, errUnreadableValue
	case (entry.Custody == CustodyChat) != (entry.Chat != ""):
		return protectedValue{}, true, errUnreadableValue
	}
	return entry, true, nil
}

func (v vaultValues) delete(versionID string) error { return v.store.Delete(versionID) }

func (v vaultValues) ids() []string { return v.store.IDs() }
