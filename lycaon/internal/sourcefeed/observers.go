package sourcefeed

import (
	"github.com/lycaon/lycaon/internal/observerset"
	"github.com/lycaon/lycaon/pkg/api"
)

// Notice contains only the change categories and addresses needed by
// in-process projections.
type Notice struct {
	FileWritesOnly bool
	// WorkspaceKind distinguishes project vs worker source events.
	WorkspaceKind api.SourceWorkspaceKind
	// WorkerIDs lists distinct worker job IDs carried by worker-kind changes.
	WorkerIDs []string
	// Changed names each changed root and path, and the source of a move.
	Changed []Address
}

// Address is one root and root-relative path.
type Address struct{ RootID, Path string }

func changeNotice(event api.SourceChangesEvent) Notice {
	writes := !event.Resync && !event.GitChanged && len(event.Changes) > 0
	changed := make([]Address, 0, len(event.Changes))
	var workerIDs []string
	seenWorkers := make(map[string]bool)
	for _, change := range event.Changes {
		writes = writes && change.Op == api.SourceChangeOpWrite && change.IsDir != nil && !*change.IsDir
		changed = append(changed, Address{RootID: change.RootID, Path: change.Path})
		if change.WorkerID != "" && !seenWorkers[change.WorkerID] {
			seenWorkers[change.WorkerID] = true
			workerIDs = append(workerIDs, change.WorkerID)
		}
		if change.FromPath != "" {
			root := change.FromRootID
			if root == "" {
				root = change.RootID
			}
			changed = append(changed, Address{RootID: root, Path: change.FromPath})
		}
	}
	return Notice{
		FileWritesOnly: writes,
		WorkspaceKind:  event.WorkspaceKind,
		WorkerIDs:      workerIDs,
		Changed:        changed,
	}
}

// Source observers receive a content-free signal only after a committed change.
var sourceObservers observerset.Set[func(project, workspace string, notice Notice)]

func Subscribe(project, workspace string, changed func(Notice)) func() {
	if changed == nil {
		return func() {}
	}
	return sourceObservers.Add(func(changedProject, changedWorkspace string, notice Notice) {
		if changedProject == project && changedWorkspace == workspace {
			changed(notice)
		}
	})
}

// SubscribeAll observes committed source changes across all projects and workspaces.
func SubscribeAll(changed func(project, workspace string, notice Notice)) func() {
	if changed == nil {
		return func() {}
	}
	return sourceObservers.Add(changed)
}

func notifySourceObservers(project, workspace string, notice Notice) {
	for changed := range sourceObservers.All() {
		changed(project, workspace, notice)
	}
}
