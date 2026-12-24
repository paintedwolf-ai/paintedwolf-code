package pythonruntime

const WorkspaceMount = "/.pw_workspace"

// DatabaseModule is the standard-library module that opens session databases
// in Python.
const DatabaseModule = "sqlite3"

// WorkspaceAvailable requires the native runtime and its trusted bootstrap.
func (r *NativeEngineRuntime) WorkspaceAvailable() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.closed && r.lib != nil && r.useTrustedBootstrap && len(r.sqliteModule) != 0
}

// WorkspaceImportCandidates names the package directory and every filename
// that the verified WASI interpreter's file finder can select. The caller
// checks these names directly using the project's own case semantics.
func WorkspaceImportCandidates() []string {
	var names []string
	for _, module := range []string{DatabaseModule, "os", "pathlib"} {
		names = append(names, module, module+".py", module+".pyc")
	}
	return names
}
