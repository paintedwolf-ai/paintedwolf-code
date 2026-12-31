package fseffect

import (
	"encoding/json"
	"errors"
)

// JSON strings replace invalid UTF-8. Store both filesystem values as byte
// strings so recovery compares exactly what the copy operation saw.
type treeEntryFields TreeEntry

type storedTreeEntry struct {
	treeEntryFields
	Rel    []byte `json:"rel"`
	Target []byte `json:"target,omitempty"`
}

func (entry TreeEntry) MarshalJSON() ([]byte, error) {
	return json.Marshal(storedTreeEntry{
		treeEntryFields: treeEntryFields(entry),
		Rel:             []byte(entry.Rel),
		Target:          []byte(entry.Target),
	})
}

func (entry *TreeEntry) UnmarshalJSON(data []byte) error {
	var stored storedTreeEntry
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	if len(stored.Rel) == 0 || stored.Kind == "symlink" && len(stored.Target) == 0 {
		return errors.New("missing tree entry path or link target")
	}
	*entry = TreeEntry(stored.treeEntryFields)
	entry.Rel = string(stored.Rel)
	entry.Target = string(stored.Target)
	return nil
}
