package enginepaths

import (
	"path/filepath"
	"strings"
)

// Names shared by state writers and confinement.
const (
	DraftsDirName            = "drafts"
	BrowserCacheDirName      = "browser-cache"
	DecideModelsDirName      = "decide-models"
	ModelfeedDirName         = "modelfeed"
	FetchCacheDirName        = "fetch-cache"
	PricingCacheDirName      = "pricing-cache"
	ExtensionsCacheDirName   = "extensions"
	ExtensionsMetaDirName    = "extensions-meta"
	SourceContentDirName     = "source-content"
	WorkerBaselinesDirName   = "worker-baselines"
	SourceObservationsDBName = "source-observations.db"
	RepoOrientationDirName   = "repo-orientation"
	// CacheDirName groups rebuildable caches that have their own subtree.
	CacheDirName              = "cache"
	DecideCacheDirName        = "decide"
	OpengrepRuntimeDirName    = "opengrep-runtime"
	SourceCatalogDirName      = "sourcecatalog"
	SessionWorktreesDirName   = "session-worktrees"
	SessionCheckpointsDirName = "session-checkpoints"
	ProjectRemovalsDirName    = "pending-project-removals"
	SSHDirName                = "ssh"
	VerifyDetectFileName      = "verify-detect.json"
	ScratchDirName            = "scratch"
	ScratchHandoverDirName    = "scratch-handover"
	SessionOutputDirName      = "session-output"
	SessionDatabaseDirName    = "session-databases"
	// ProgramTempDirName is the folder inside session scratch that programs
	// receive as TMPDIR.
	ProgramTempDirName = ".tmp"
)

// SSHRootUnder returns host-managed SSH reference data.
func SSHRootUnder(stateRoot string) string {
	return filepath.Join(strings.TrimSpace(stateRoot), SSHDirName)
}

// SSHKnownHostsMirrorUnder returns the read-only host-key mirror.
func SSHKnownHostsMirrorUnder(stateRoot string) string {
	return filepath.Join(SSHRootUnder(stateRoot), "known_hosts")
}

// DraftsRootUnder returns the draft-workspace parent under an engine state root.
func DraftsRootUnder(stateRoot string) string {
	return filepath.Join(strings.TrimSpace(stateRoot), DraftsDirName)
}

// DraftWorkspaceUnder returns one draft project's workspace directory.
func DraftWorkspaceUnder(stateRoot, projectID string) string {
	return filepath.Join(DraftsRootUnder(stateRoot), strings.TrimSpace(projectID))
}

// BrowserCacheRootUnder returns the managed-browser cache directory.
func BrowserCacheRootUnder(stateRoot string) string {
	return filepath.Join(strings.TrimSpace(stateRoot), BrowserCacheDirName)
}

// DecideModelsRootUnder returns the decision engine's checkpoint cache.
func DecideModelsRootUnder(stateRoot string) string {
	return filepath.Join(strings.TrimSpace(stateRoot), DecideModelsDirName)
}

// DecideCacheRootUnder returns the decision engine's device verdict and
// compiled GPU kernels, rebuilt by measuring again.
func DecideCacheRootUnder(stateRoot string) string {
	return filepath.Join(strings.TrimSpace(stateRoot), CacheDirName, DecideCacheDirName)
}

// ModelfeedRootUnder returns the model-feed cache directory.
func ModelfeedRootUnder(stateRoot string) string {
	return filepath.Join(strings.TrimSpace(stateRoot), ModelfeedDirName)
}

// FetchCacheRootUnder returns the fetch-cache directory.
func FetchCacheRootUnder(stateRoot string) string {
	return filepath.Join(strings.TrimSpace(stateRoot), FetchCacheDirName)
}

// RepoOrientationRootUnder returns rebuildable project orientation observations.
func RepoOrientationRootUnder(stateRoot string) string {
	return filepath.Join(strings.TrimSpace(stateRoot), RepoOrientationDirName)
}

// SourceCatalogCacheRootUnder returns the rebuildable per-tree source catalog
// generations that search and the file picker read.
func SourceCatalogCacheRootUnder(stateRoot string) string {
	return filepath.Join(strings.TrimSpace(stateRoot), CacheDirName, SourceCatalogDirName)
}

// OpengrepRuntimeRootUnder returns the host-prepared read-only runtime store
// for the bundled OpenGrep engine, keyed by installed binary digest.
func OpengrepRuntimeRootUnder(stateRoot string) string {
	return filepath.Join(strings.TrimSpace(stateRoot), CacheDirName, OpengrepRuntimeDirName)
}

// PricingCacheRootUnder returns the pricing-feed disk cache directory.
func PricingCacheRootUnder(stateRoot string) string {
	return filepath.Join(strings.TrimSpace(stateRoot), PricingCacheDirName)
}

// ExtensionsCacheRootUnder returns the content-addressed extension pack body cache.
func ExtensionsCacheRootUnder(stateRoot string) string {
	return filepath.Join(strings.TrimSpace(stateRoot), ExtensionsCacheDirName)
}

// ExtensionsMetaRootUnder returns the community meta-pack cache directory.
func ExtensionsMetaRootUnder(stateRoot string) string {
	return filepath.Join(strings.TrimSpace(stateRoot), ExtensionsMetaDirName)
}

// VerifyDetectPathUnder returns the verify-command detection cache file.
func VerifyDetectPathUnder(stateRoot string) string {
	return filepath.Join(strings.TrimSpace(stateRoot), VerifyDetectFileName)
}

// SessionWorktreesRootUnder returns worktree storage outside project roots.
func SessionWorktreesRootUnder(stateRoot string) string {
	return filepath.Join(strings.TrimSpace(stateRoot), SessionWorktreesDirName)
}

// ProjectWorktreeDir returns the per-project parent for session worktrees, keyed by ProjectKey.
func ProjectWorktreeDir(worktreeRoot, projectDir string) string {
	return filepath.Join(strings.TrimSpace(worktreeRoot), ProjectKey(projectDir))
}

// SessionWorktreeDir returns one session's worktree directory.
func SessionWorktreeDir(worktreeRoot, projectDir, sessionID string) string {
	return filepath.Join(ProjectWorktreeDir(worktreeRoot, projectDir), strings.TrimSpace(sessionID))
}

// SessionCheckpointsRootUnder returns checkpoint storage outside project roots.
// Checkpoints remain unreadable to confined commands.
func SessionCheckpointsRootUnder(stateRoot string) string {
	return filepath.Join(strings.TrimSpace(stateRoot), SessionCheckpointsDirName)
}

// ProjectCheckpointDir returns checkpoint storage keyed by a source root's stored path.
func ProjectCheckpointDir(checkpointRoot, projectDir string) string {
	return filepath.Join(strings.TrimSpace(checkpointRoot), SavedRootKey(projectDir))
}

// ProjectRemovalsRootUnder holds the folders of deleted projects until they are gone.
// No project can have a folder in it.
func ProjectRemovalsRootUnder(stateRoot string) string {
	return filepath.Join(strings.TrimSpace(stateRoot), ProjectRemovalsDirName)
}

// ActionWorkRootUnder holds private staging directories for active tool invocations.
func ActionWorkRootUnder(stateRoot string) string { return filepath.Join(stateRoot, "action-work") }

// ActionWorkPrefix starts the name of every directory in ActionWorkRootUnder.
const ActionWorkPrefix = "action-"

// ScratchRootUnder returns the parent of every session's scratch folder. Only
// the engine writes it, so no agent can replace another session's folder.
func ScratchRootUnder(stateRoot string) string {
	return filepath.Join(strings.TrimSpace(stateRoot), ScratchDirName)
}

// SessionScratchUnder returns one session's private scratch folder. Every
// session, coordinator or worker, has its own folder directly under the root.
func SessionScratchUnder(stateRoot, folderName string) string {
	return filepath.Join(ScratchRootUnder(stateRoot), folderName)
}

// ProgramTempUnder returns the temporary folder programs receive inside one
// session's scratch. Its files are throwaway and never enter source history.
func ProgramTempUnder(sessionScratch string) string {
	return filepath.Join(strings.TrimSpace(sessionScratch), ProgramTempDirName)
}

// SessionScratchOwner reports the scratch folder holding path and its basename.
// Both paths are compared as given, so callers pass canonical forms.
func SessionScratchOwner(stateRoot, path string) (scratch, folderName string, ok bool) {
	rel, err := filepath.Rel(ScratchRootUnder(stateRoot), filepath.Clean(path))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", "", false
	}
	folderName, _, _ = strings.Cut(rel, string(filepath.Separator))
	return SessionScratchUnder(stateRoot, folderName), folderName, true
}

// SessionOutputRootUnder holds host-published command copies outside writable scratch.
func SessionOutputRootUnder(stateRoot string) string {
	return filepath.Join(strings.TrimSpace(stateRoot), SessionOutputDirName)
}

// SessionOutputUnder returns the host-owned output folder for one session.
func SessionOutputUnder(stateRoot, folderName string) string {
	return filepath.Join(SessionOutputRootUnder(stateRoot), folderName)
}

// AgentWorkspaceRootsUnder returns state subtrees granted to confined commands.
func AgentWorkspaceRootsUnder(stateRoot string) []string {
	return []string{
		DraftsRootUnder(stateRoot),
		WorkerBranchesRootUnder(stateRoot),
		SessionWorktreesRootUnder(stateRoot),
		BrowserCacheRootUnder(stateRoot),
	}
}
