package projectpaths

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// DatabaseAccess is the kind of ordinary access refused on a managed
// database. Each kind is published as one boolean fact.
type DatabaseAccess string

const (
	DatabaseRawRead  DatabaseAccess = "database_raw_read"
	DatabaseCopy     DatabaseAccess = "database_copy"
	DatabaseWrite    DatabaseAccess = "database_write"
	DatabaseMetadata DatabaseAccess = "database_metadata"
	DatabaseResolve  DatabaseAccess = "database_resolve"
	DatabaseLaunch   DatabaseAccess = "database_launch"
)

// publish names each fact where it is written, so an access without a
// declared fact cannot reach the policy.
func (a DatabaseAccess) publish(data map[string]any) {
	switch a {
	case DatabaseRawRead:
		data[string(DatabaseRawRead)] = true
	case DatabaseCopy:
		data[string(DatabaseCopy)] = true
	case DatabaseWrite:
		data[string(DatabaseWrite)] = true
	case DatabaseMetadata:
		data[string(DatabaseMetadata)] = true
	case DatabaseResolve:
		data[string(DatabaseResolve)] = true
	case DatabaseLaunch:
		data[string(DatabaseLaunch)] = true
	}
}

// DatabaseRefusal refuses an ordinary operand that addresses the database
// namespace. The refusal is a PathError whose cause is the typed rejection,
// so owners that convert path errors keep its code and facts.
func DatabaseRefusal(p *ProgramPaths, operand string, write bool) error {
	access := DatabaseRawRead
	if write {
		access = DatabaseWrite
	}
	return databaseRefusal(p, operand, access)
}

func databaseRefusal(p *ProgramPaths, operand string, access DatabaseAccess) error {
	reject := DatabaseRejection(p, operand, access)
	return &PathError{Code: reject.Code, Operand: operand, Cause: reject}
}

// DatabasePrivateRefusal refuses an operand whose reached identity lies in
// private database storage, such as a link into it.
func DatabasePrivateRefusal(tc tools.ToolContext, boundary *sandbox.Boundary, operand string) error {
	return &PathError{Code: policycode.CommandDatabasePrivatePath, Operand: operand, Cause: &toolrejection.ToolReject{
		Code: policycode.CommandDatabasePrivatePath, Data: map[string]any{"path": operand}, NoFallback: true, DatabaseRecovery: DatabaseRecovery(tc, boundary, nil, ""),
	}}
}

// databaseFault answers for a database address in a chat whose databases could
// not be opened. Nothing is known about the operand itself.
func databaseFault(fault error, operand string) *toolrejection.ToolReject {
	stop := DatabaseStop(shell.Kind(fault), fault, shell.Result{})
	stop.Data["path"] = operand
	return stop
}

// DatabaseRejection classifies operand against the namespace: private
// storage, a name no visible entry matches, or a protected entry.
func DatabaseRejection(p *ProgramPaths, operand string, access DatabaseAccess) *toolrejection.ToolReject {
	if fault := p.context.Host.DatabaseFault; fault != nil {
		return databaseFault(fault, operand)
	}
	code := policycode.CommandDatabaseOperandProtected
	var entry *workspace.Entry
	address := operand
	if decoded, uri := databaseURI(operand); uri {
		address = decoded
	}
	if DatabasePrivate(p, address) {
		code = policycode.CommandDatabasePrivatePath
	} else if _, e, err := DatabaseOperand(p, address); err == nil {
		entry = &e
	} else if abs, _ := DatabasePath(p, address); abs != DatabaseDir(p.ToolContext()) && errors.Is(err, shell.ErrUnknownName) {
		// The namespace itself is a protected directory, not a name.
		code = policycode.CommandDatabaseNameUnknown
	}
	data := map[string]any{"path": operand}
	if code == policycode.CommandDatabaseOperandProtected {
		access.publish(data)
	}
	return &toolrejection.ToolReject{Code: code, Data: data, NoFallback: true, DatabaseRecovery: DatabaseRecovery(p.ToolContext(), p.boundary, entry, "")}
}

// RefineDatabaseAccess narrows a read of an entry by the refusing command's
// catalog name and family, returning an amended copy when it changes. Write
// and launch are already decided by the producer.
func RefineDatabaseAccess(cause error, command, family string) error {
	existing := toolrejection.AsToolReject(cause)
	if existing == nil || existing.Code != policycode.CommandDatabaseOperandProtected || existing.Data[string(DatabaseRawRead)] != true {
		return cause
	}
	var access DatabaseAccess
	switch family {
	case "mutation", "archive":
		access = DatabaseCopy
	case "metadata":
		// Commands in the metadata family that read file bytes stay raw reads.
		switch command {
		case "wc", "diff", "cmp":
			return cause
		}
		access = DatabaseMetadata
	case "paths":
		access = DatabaseResolve
	default:
		return cause
	}
	reject, amended := toolrejection.Amend(cause)
	if reject == nil {
		return cause
	}
	delete(reject.Data, string(DatabaseRawRead))
	access.publish(reject.Data)
	return amended
}

// DatabasePrivate reports an operand, or a SQLite URI alias, inside the
// host's private database storage.
func DatabasePrivate(p *ProgramPaths, operand string) bool {
	frame := p.ToolContext().Host.Databases
	if frame == nil {
		return false
	}
	private := func(value string) bool {
		raw, ok := databaseRaw(p, value)
		return ok && frame.Protects(raw)
	}
	if private(operand) {
		return true
	}
	decoded, uri := databaseURI(operand)
	return uri && private(decoded)
}

// DatabaseRecovery resolves live recovery facts for the producer's own
// session and profile. entry, when set, is preferred for discovery.
func DatabaseRecovery(tc tools.ToolContext, boundary *sandbox.Boundary, entry *workspace.Entry, relation string) toolrejection.DatabaseRecoveryResolver {
	frame := tc.Host.Databases
	if frame == nil {
		return nil
	}
	var rootID, label string
	recordsEntry := false
	if entry != nil {
		rootID, label, recordsEntry = entry.RootID(), entry.Label, entry.Records()
	}
	return func(ctx context.Context, session, profile string) (toolrejection.DatabaseRecovery, bool) {
		if session == "" || session != tc.Identity.SessionID || profile != tc.ProfileID() {
			return toolrejection.DatabaseRecovery{}, false
		}
		visible, err := frame.Visible(ctx)
		if err != nil {
			return toolrejection.DatabaseRecovery{}, false
		}
		out := toolrejection.DatabaseRecovery{Namespace: workspace.QuotedNamespace(frame.Namespace())}
		readOnly := true
		entryMatched := false
		hasWorkspaceRoot := false
		var writable []string
		writableMore := 0
		discoveryReadOnly := false
		for _, e := range visible {
			// The records entry is offered only for a statement that read it.
			if e.Records() {
				continue
			}
			operand, _, entryReadOnly := frame.Operand(e.RootID(), e.Label)
			if operand == "" {
				continue
			}
			for _, r := range tc.Source.Roots {
				if !r.Outside && r.ID == e.RootID() {
					hasWorkspaceRoot = true
					break
				}
			}
			if len(out.Visible) == 0 {
				discoveryReadOnly = entryReadOnly
			}
			if len(out.Visible) < toolrejection.DatabaseVisibleCap {
				out.Visible = append(out.Visible, operand)
			} else {
				out.More++
			}
			if !entryReadOnly {
				if len(writable) < toolrejection.DatabaseVisibleCap {
					writable = append(writable, operand)
				} else {
					writableMore++
				}
			}
			if !recordsEntry && e.RootID() == rootID && e.Label == label {
				out.Discovery, out.Relation, readOnly, entryMatched = operand, relation, entryReadOnly, true
			}
		}
		if recordsEntry {
			out.Discovery, out.Relation, readOnly, entryMatched = frame.RecordsOperand(), relation, true, true
		}
		if entry != nil && !entryMatched && relation != "" {
			return toolrejection.DatabaseRecovery{}, false
		}
		if out.Discovery == "" && len(out.Visible) > 0 {
			out.Discovery = out.Visible[0]
			if !recordsEntry {
				readOnly = discoveryReadOnly
			}
			out.Relation = ""
		}
		if boundary != nil {
			mutation, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
			authority, err := boundary.CommandAuthority(ctx, profile)
			out.Save = err == nil && authority.Effects.Allows(mutation) && !tc.Source.AskMode && !tc.Source.ReadOnly
			out.Writable = out.Save && out.Discovery != "" && !readOnly
			if out.Save {
				if entryMatched && !readOnly && out.Discovery != "" {
					out.Roots = []string{out.Discovery}
				} else if len(writable) > 0 {
					out.Roots = writable
					out.RootsMore = writableMore
				}
			}
			out.Python = hasWorkspaceRoot && WorkspaceImportAvailable(ctx, tc, boundary)
		}
		return out, true
	}
}

// databaseRaw is the absolute spelling DatabasePath classifies.
func databaseRaw(p *ProgramPaths, value string) (string, bool) {
	tc := p.ToolContext()
	dir := DatabaseDir(tc)
	if dir == "" {
		return "", false
	}
	raw := filepath.FromSlash(value)
	label := "@" + tc.Host.Databases.Namespace()
	if len(raw) >= len(label) && strings.EqualFold(raw[:len(label)], label) && (len(raw) == len(label) || raw[len(label)] == filepath.Separator) {
		raw = dir + raw[len(label):]
	}
	if p.Cwd().Abs == dir && (raw == "." || raw == "") {
		raw = dir
	}
	if strings.EqualFold(raw, dir+string(filepath.Separator)) {
		raw = dir
	}
	if !filepath.IsAbs(raw) {
		raw = p.Cwd().Abs + string(filepath.Separator) + raw
	}
	return raw, true
}
