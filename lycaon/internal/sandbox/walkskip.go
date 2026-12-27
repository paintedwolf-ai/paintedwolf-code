package sandbox

import (
	"io/fs"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

const vcsDirName = ".git"

// IsHiddenName reports whether a name is dot-prefixed.
func IsHiddenName(name string) bool {
	return strings.HasPrefix(name, ".")
}

// IsVCSDirBaseName reports whether baseName is VCS metadata (.git).
func IsVCSDirBaseName(baseName string) bool {
	return baseName == vcsDirName
}

// IsGitlinkDirEntry reports whether entry is a regular .git file whose first line starts with "gitdir:".
func IsGitlinkDirEntry(baseName, absPath string, entry fs.DirEntry) bool {
	if !IsVCSDirBaseName(baseName) || entry == nil || entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 {
		return false
	}
	return gitrepo.IsGitlinkFile(absPath)
}

// IsEngineOverlayBaseName reports whether baseName is the project settings overlay.
func IsEngineOverlayBaseName(baseName string) bool {
	return baseName == settingsoverlay.DirName()
}

// ShouldSkipDirBaseName reports whether baseName is engine overlay or VCS metadata.
func ShouldSkipDirBaseName(baseName string) bool {
	return IsVCSDirBaseName(baseName) || IsEngineOverlayBaseName(baseName) || enginepaths.IsWorkerPlacementDirName(baseName)
}

// ShouldSkipDir reports whether a directory lies under engine overlay or VCS metadata.
func ShouldSkipDir(relSlash, baseName string) bool {
	if ShouldSkipDirBaseName(baseName) {
		return true
	}
	return pathHasDirSegment(relSlash, vcsDirName) ||
		pathHasDirSegment(relSlash, settingsoverlay.DirName())
}

func pathHasDirSegment(relSlash, dirName string) bool {
	return relSlash == dirName ||
		strings.HasPrefix(relSlash, dirName+"/") ||
		strings.Contains(relSlash, "/"+dirName+"/")
}

// OmitWorkerPath keeps Git, project policy and worker placement out of worker results.
func OmitWorkerPath(rel string) bool {
	rel = enginepaths.NormalizeRepoRel(rel)
	if rel == "" || rel == "." {
		return true
	}
	for part := range strings.SplitSeq(rel, "/") {
		if ShouldSkipDirBaseName(part) {
			return true
		}
	}
	return false
}
