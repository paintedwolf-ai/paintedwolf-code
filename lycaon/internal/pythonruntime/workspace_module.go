package pythonruntime

import (
	_ "embed"
	"strconv"
)

const WorkspaceMount = "/.pw_workspace"

//go:embed workspace.py
var workspaceModule string

// A fallback finder preserves ordinary project imports and the installed
// sqlite3 module. No host path or authority is interpolated into the guest.
func workspaceBootstrap() string {
	return `import sys, importlib.machinery
class _WorkspaceFinder:
    def find_spec(self, fullname, path=None, target=None):
        if fullname == "workspace":
            return importlib.machinery.ModuleSpec(fullname, self)
    def create_module(self, spec):
        return None
    def exec_module(self, module):
        module._device = ` + strconv.Quote(WorkspaceMount+"/query") + `
        exec(compile(` + strconv.Quote(workspaceModule) + `, "<workspace>", "exec"), module.__dict__)
sys.meta_path.append(_WorkspaceFinder())
`
}

// WorkspaceAvailable requires the native runtime and its trusted importer.
func (r *NativeEngineRuntime) WorkspaceAvailable() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.closed && r.lib != nil && r.useTrustedBootstrap && workspaceModule != ""
}

// WorkspaceImportCandidates names the package directory and every filename
// that the verified WASI interpreter's file finder can select. The caller
// checks these names directly using the project's own case semantics.
func WorkspaceImportCandidates() []string {
	return []string{"workspace", "workspace.py", "workspace.pyc"}
}
