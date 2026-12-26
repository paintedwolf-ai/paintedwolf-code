package backup

import (
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/localdata"
)

// Version 1 shipped before configured command programs and worker recovery joined the backup set.
var archiveV1Files = []string{
	"approvals.yaml", "file-summaries.yaml", "history-retention.json", "limits.yaml",
	"logview.yaml", "model-policy.yaml", "power.yaml", "pricing.yaml", "providers.local.yaml",
	"review.yaml", "scan-hints.yaml", "scanners.yaml", "security-scanners.yaml", "settings.yaml",
	"store.db", "trust-surfaces.yaml", "web-research-config.yaml",
}

var archiveV1Directories = []string{
	"app-state-v1", "document-outbox", "drafts", "projects", "session-checkpoints",
	"source-content", "worker-baselines", "worker-branches",
}

// Version 2 added configured command programs.
var archiveV2Files = append(slices.Clone(archiveV1Files), "command-programs.yaml")

var archiveV2Directories = archiveV1Directories

func archiveScope(version int, currentFiles, currentDirectories []string) ([]string, []string, error) {
	switch version {
	case 1:
		return archiveV1Files, archiveV1Directories, nil
	case 2:
		return archiveV2Files, archiveV2Directories, nil
	case FormatVersion:
		return currentFiles, currentDirectories, nil
	default:
		return nil, nil, &InvalidError{Detail: fmt.Sprintf("unsupported format_version %d", version)}
	}
}

// An earlier format could not hold every path of the current one. Its silence says nothing about the
// device's own files, so those stay. State bound to the replaced store is replaced with it; the live
// content stays in the transaction's pre-image.
func upgradeArchiveScope(manifest Manifest) Manifest {
	if manifest.FormatVersion >= FormatVersion {
		return manifest
	}
	manifest.ReplaceRelPaths = addStoreCoupled(manifest.ReplaceRelPaths, localdata.BackupRelPaths())
	manifest.ReplaceRelDirs = addStoreCoupled(manifest.ReplaceRelDirs, localdata.BackupRelDirs())
	manifest.FormatVersion = FormatVersion
	return manifest
}

func addStoreCoupled(archived, current []string) []string {
	scope := slices.Clone(archived)
	for _, name := range current {
		if entry, ok := localdata.LookupConfigRootEntry(name); ok && entry.StoreCoupled && !slices.Contains(scope, name) {
			scope = append(scope, name)
		}
	}
	slices.Sort(scope)
	return scope
}
