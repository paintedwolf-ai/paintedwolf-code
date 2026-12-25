package projectsource

import (
	"strings"

	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

func (p sourceMutationPlan) ledgerInput(operationID string) sourceledger.RecordInput {
	in := sourceledger.RecordInput{
		ProjectID: p.ProjectID, BranchID: p.BranchID,
		RecordLocation: sourceledger.RecordLocation{RootID: p.RootID, Path: p.Path, EntryKind: sourceledger.EntryKindFile}, Origin: api.SourceChangeOriginUser, PersonID: p.PersonID,
		SessionID: strings.TrimSpace(p.SessionID), Turn: p.Turn, OperationID: operationID,
		FileID:               p.FileID,
		DerivedFromVersionID: p.DerivedFromVersionID, Cause: p.Cause,
	}
	if p.Agent != nil {
		in.Origin, in.PersonID = api.SourceChangeOriginAgent, ""
		in.JobID, in.ToolCallID, in.ToolName = p.Agent.JobID, p.Agent.ToolCallID, p.Agent.ToolName
	}
	switch p.EntryKind {
	case SourceEntryFile:
	case SourceEntryFolder:
		in.EntryKind = sourceledger.EntryKindDirectory
	case SourceEntryLink:
		in.EntryKind = sourceledger.EntryKindLink
	}
	traits := p.Kind.traits()
	if p.NativeTrash != nil && traits.recovery {
		in.NativeRecovery = &sourceledger.NativeRecoveryBinding{Key: p.NativeTrash.RecoveryKey, Restore: p.Kind == sourcePlanRestore}
	} else if p.EntryRecoveryKey != "" && traits.recovery {
		in.NativeRecovery = &sourceledger.NativeRecoveryBinding{Key: p.EntryRecoveryKey, Restore: p.Kind == sourcePlanRestore}
	}
	in.Op = traits.op
	switch traits.op {
	case api.SourceChangeOpWrite:
		in.Before, in.After, in.BeforeSHA256, in.AfterSHA256 = p.Before, p.After, p.BaseSHA256, p.AfterSHA
		in.BeforeSize, in.AfterSize = int64(len(p.Before)), int64(len(p.After))
	case api.SourceChangeOpCreate:
		in.After, in.AfterSHA256, in.AfterSize = p.After, p.AfterSHA, p.AfterSize
		if p.Kind == sourcePlanCreate && p.EntryKind == SourceEntryFile && p.AfterSHA == "" {
			in.After, in.AfterSHA256 = []byte{}, textfile.SHA256(nil)
		}
	case api.SourceChangeOpRename:
		in.FromPath, in.FromRootPath = p.FromPath, p.RootPath
		in.Before, in.After = p.Before, p.After
		in.BeforeSHA256, in.AfterSHA256 = p.BaseSHA256, p.AfterSHA
		in.BeforeSize, in.AfterSize = p.BeforeSize, p.AfterSize
	case api.SourceChangeOpDelete:
		in.Before, in.BeforeSHA256, in.BeforeSize = p.Before, p.BaseSHA256, p.BeforeSize
		in.MovedTo = p.MovedTo
	}
	return in
}

func (p sourceMutationPlan) ledgerInputs(operationID string) []sourceledger.RecordInput {
	if p.AgentEffect != nil {
		return []sourceledger.RecordInput{p.AgentEffect.Record}
	}
	if p.Kind != sourcePlanBatchWrite {
		return []sourceledger.RecordInput{p.ledgerInput(operationID)}
	}
	inputs := make([]sourceledger.RecordInput, 0, len(p.Writes))
	for _, write := range p.Writes {
		if !write.Changed {
			continue
		}
		in := write.ledgerInput(operationID)
		in.BatchID = p.BatchID
		inputs = append(inputs, in)
	}
	return inputs
}

// sourceChanges flattens one plan into file changes.
func (p sourceMutationPlan) sourceChanges() []sourcefeed.Change {
	if p.AgentEffect != nil {
		change := p.AgentEffect.Change
		if change.IsDir == nil && p.AgentEffect.Record.EntryKind != "" {
			isDir := p.AgentEffect.Record.EntryKind == sourceledger.EntryKindDirectory
			change.IsDir = &isDir
		}
		return []sourcefeed.Change{arrivedAt(change, p.AgentEffect.Record.MovedTo)}
	}
	if p.Kind == sourcePlanBatchWrite {
		changes := make([]sourcefeed.Change, 0, len(p.Writes))
		for _, write := range p.Writes {
			if write.Changed {
				changes = append(changes, write.sourceChanges()...)
			}
		}
		return changes
	}
	absPath := p.AbsPath
	if absPath == "" {
		absPath = p.ToAbs
	}
	change := sourcefeed.Change{ProjectID: p.ProjectID, WorkspaceID: p.WorkspaceID,
		WorkspaceKind: api.SourceWorkspaceKindProject, BranchID: p.BranchID, RootID: p.RootID, Path: p.Path,
		Origin: api.SourceChangeOriginUser, SessionID: strings.TrimSpace(p.SessionID), Turn: p.Turn, AbsPath: absPath}
	if p.Agent != nil {
		change.Origin, change.JobID, change.ToolCallID = api.SourceChangeOriginAgent, p.Agent.JobID, p.Agent.ToolCallID
		if p.Agent.WorkspaceKind != "" {
			change.WorkspaceKind = p.Agent.WorkspaceKind
		}
	}
	if sourceLifecycleKind(p.Kind) {
		isDir := p.EntryKind == SourceEntryFolder
		change.IsDir = &isDir
	}
	change.Op = p.Kind.traits().op
	switch change.Op {
	case api.SourceChangeOpWrite:
		change.AfterSHA256 = p.AfterSHA
	case api.SourceChangeOpRename:
		change.FromPath = p.FromPath
		change.AbsPath, change.FromAbsPath = p.ToAbs, p.FromAbs
		change.AfterMode, change.HasAfterMode = p.BeforeMode, p.BeforeMode != 0
	case api.SourceChangeOpCreate, api.SourceChangeOpDelete:
		// The base change already describes creation and deletion.
	}
	return []sourcefeed.Change{arrivedAt(change, p.MovedTo)}
}
