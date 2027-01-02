package db

// UnsavedEditorText selects the editor documents whose text no file holds: typed
// text, or an agent edit held for a deleted file.
const UnsavedEditorText = `(dirty=1 OR (absent=1 AND held_agent_version_id<>''))`
