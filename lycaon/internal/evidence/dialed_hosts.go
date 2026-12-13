package evidence

import (
	"net/url"
	"strings"
)

// DialedHostSourceTool identifies the mediated egress plane.
const DialedHostSourceTool = "network_egress"

// Contact is how this chat reached a host.
type Contact uint8

const (
	ContactNone Contact = iota
	// ContactRetrieval is a retrieval capability reaching one of its sources.
	ContactRetrieval
	// ContactAudited is this chat's own dial, allowed only because the chat
	// had read nothing untrusted: the record is its audit, and it vouches for
	// the host only while the chat stays that way.
	ContactAudited
	// ContactOwn is this chat's own dial, reviewed or made once the chat had
	// read untrusted content.
	ContactOwn
)

// contactHandlePrefixes is the contact handle grammar: ContactRecord writes
// these prefixes and contactOfHandle reads them. Ledgers persist the handles.
var contactHandlePrefixes = map[Contact]string{
	ContactRetrieval: "retrieved_host#",
	ContactAudited:   "audited_host#",
	ContactOwn:       "dialed_host#",
}

// ContactRecord records how this chat reached host. There is no record for
// ContactNone, an undeclared contact or a value that is not a plain host.
func ContactRecord(contact Contact, host string) (Record, bool) {
	prefix, ok := contactHandlePrefixes[contact]
	host = strings.ToLower(strings.TrimSpace(host))
	if !ok || host == "" || strings.ContainsAny(host, "/ \t") {
		return Record{}, false
	}
	return Record{
		Handle:     prefix + host,
		Kind:       "network",
		Shape:      ShapeURL,
		Fidelity:   FidelityStructured,
		SourceTool: DialedHostSourceTool,
		URL:        (&url.URL{Scheme: "https", Host: host}).String(),
	}, true
}

func contactOfHandle(handle string) Contact {
	for contact, prefix := range contactHandlePrefixes {
		if strings.HasPrefix(handle, prefix) {
			return contact
		}
	}
	return ContactNone
}
