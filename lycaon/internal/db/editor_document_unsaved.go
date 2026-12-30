package db

// UnsavedEditorText is true of a document that carries text its file does not:
// typing, or an agent's edit that waits for a save.
const UnsavedEditorText = `(dirty=1 OR held_agent_version_id<>'')`
