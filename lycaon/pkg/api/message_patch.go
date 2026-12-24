package api

import "reflect"

// patchReplaces are taken from the patch even when it leaves them empty.
var patchReplaces = DeclareFields[Message](FieldSet{
	"ID":                   "the patch names the row it updates",
	"Content":              "content, its parts and replay state replace together",
	"ContentParts":         "content, its parts and replay state replace together",
	"ModelReasoning":       "content, its parts and replay state replace together",
	"CompactionCheckpoint": "a patch may clear the checkpoint mark",
})

// patchKeeps are never taken from a patch.
var patchKeeps = DeclareFields[Message](FieldSet{
	"Origin":              "provenance is fixed when the row is appended",
	"Authority":           "provenance is fixed when the row is appended",
	"TrustTier":           "provenance is fixed when the row is appended",
	"AuthorPersonID":      "the author is fixed when the row is appended",
	"WorkerID":            "stamped from the worker context when the row is appended",
	"NavigationRefs":      "the host resolves them from the text of the changed row",
	"NoteCarrierID":       "the host names the carrier when the note is appended",
	"HostSignalID":        "names the host signal the row was appended for",
	"HostSecretRedaction": "the storage screen writes it after the merge",
	"Ord":                 "the creation ordinal is immutable",
	"Seq":                 "the store advances the mutation clock",
	"Status":              "stamped from the live stream after the merge",
	"ComposingTokens":     "stamped from the live stream after the merge",
	"GeneratingTokens":    "stamped from the live stream after the merge",
})

// MergeMessagePatch applies a patch's live fields while preserving stable
// metadata. Every other field the patch sets replaces the stored value; an
// empty one keeps it, and an empty but non-nil list replaces it.
func MergeMessagePatch(existing, patch Message) Message {
	merged := existing
	out := reflect.ValueOf(&merged).Elem()
	from := reflect.ValueOf(patch)
	for i := range out.NumField() {
		name := out.Type().Field(i).Name
		if patchKeeps.Has(name) {
			continue
		}
		if patchReplaces.Has(name) || !from.Field(i).IsZero() {
			out.Field(i).Set(from.Field(i))
		}
	}
	return merged
}
