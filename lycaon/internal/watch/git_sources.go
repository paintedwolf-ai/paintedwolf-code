package watch

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/git"
)

const (
	sourceStatusCursorKey  = "source:status"
	SourceStatusUnreadable = "cannot be read at the moment"
)

func gitRefCursorKey(altIdx int) string {
	return fmt.Sprintf("git_ref:state:%d", altIdx)
}

func formatGitRefState(oid string, exists bool) string {
	if !exists || strings.TrimSpace(oid) == "" {
		return "missing"
	}
	return "oid:" + strings.TrimSpace(oid)
}

func parseGitRefState(state string) (oid string, exists bool) {
	if rest, ok := strings.CutPrefix(strings.TrimSpace(state), "oid:"); ok && rest != "" {
		return rest, true
	}
	return "", false
}

// NotifyWorkspaceChange reconciles live file_change and git_ref watches matching projectID or rootDir.
func (s *Store) NotifyWorkspaceChange(ctx context.Context, projectID, rootDir string) error {
	if !s.Configured() {
		return nil
	}
	return notifyWorkspaceChange(s, ctx, projectID, rootDir)
}

func notifyWorkspaceChange(s *Store, ctx context.Context, projectID, rootDir string) error {
	query := `SELECT ` + registrationColumns + workspaceWatchesSQL
	var args []any
	if strings.TrimSpace(projectID) != "" {
		query += ` AND project_id = ?`
		args = append(args, strings.TrimSpace(projectID))
	}
	query += ` ORDER BY seq ASC`

	regs, err := queryRegistrations(ctx, s, s.db, query, args...)
	if err != nil {
		return err
	}
	cleanDir := ""
	if strings.TrimSpace(rootDir) != "" {
		if abs, err := filepath.Abs(rootDir); err == nil {
			cleanDir = filepath.Clean(abs)
		}
	}
	var failed []error
	for _, reg := range regs {
		if cleanDir != "" && !regMatchesRootDir(reg, cleanDir) {
			continue
		}
		_, err := reconcileSourceWatch(s, ctx, reg)
		failed = append(failed, err)
	}
	return errors.Join(failed...)
}

// A source watch is lost only when its grant is revoked or its root folder is
// gone; other read failures keep it live and surface unreadable status.
func handleSourceReadError(s *Store, ctx context.Context, reg Registration, kind, rootPath string, readErr error) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if ok, err := authorizeSourceRead(ctx, s, reg, kind); err != nil {
		return false, err
	} else if !ok {
		return true, nil
	}
	if _, statErr := os.Stat(rootPath); errors.Is(statErr, fs.ErrNotExist) {
		return true, markSourceWatchUnavailable(s, ctx, reg)
	}
	if reg.Cursors[sourceStatusCursorKey] != SourceStatusUnreadable {
		readErr = errors.Join(readErr, updateWatchCursor(s, ctx, reg.WatchID, sourceStatusCursorKey, SourceStatusUnreadable))
	}
	return false, readErr
}

func regMatchesRootDir(reg Registration, cleanDir string) bool {
	for _, g := range reg.Authority.Roots {
		if g.Path != "" {
			if abs, err := filepath.Abs(g.Path); err == nil && filepath.Clean(abs) == cleanDir {
				return true
			}
		}
	}
	for _, p := range reg.Authority.RootPaths {
		if abs, err := filepath.Abs(p); err == nil && filepath.Clean(abs) == cleanDir {
			return true
		}
	}
	if reg.Authority.ProjectDir != "" {
		if abs, err := filepath.Abs(reg.Authority.ProjectDir); err == nil && filepath.Clean(abs) == cleanDir {
			return true
		}
	}
	return false
}

func reconcileSourceWatchByID(s *Store, ctx context.Context, watchID string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	reg, err := loadRegistrationByIDTx(ctx, tx, watchID)
	_ = tx.Rollback()
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !reg.Lifecycle.State.IsWatching() {
		s.sampler.unsubscribeWatch(reg.WatchID, s.heap)
		return false, nil
	}
	return reconcileSourceWatch(s, ctx, reg)
}

func emitSourceWatchMatch(s *Store, ctx context.Context, reg Registration, match MatchInput, cursorUpdates map[string]string) (bool, error) {
	if reg.Owner.Kind == OwnerPerson {
		return recordStandingSourceTrigger(ctx, s.Standing(), reg, match, cursorUpdates)
	}
	_, recorded, err := s.RecordMatch(ctx, reg.WatchID, match, cursorUpdates)
	return recorded, err
}

func markSourceWatchUnavailable(s *Store, ctx context.Context, reg Registration) error {
	if reg.Owner.Kind == OwnerPerson {
		sw, err := s.Standing().Get(ctx, reg.Owner.ProjectID, reg.WatchID)
		if err != nil || sw.Revision != reg.Lifecycle.Revision {
			return err
		}
		return suspendStanding(ctx, s.Standing(), sw, "source_unavailable")
	}
	return s.MarkSourceLost(ctx, reg.WatchID)
}

func reconcileSourceWatch(s *Store, ctx context.Context, reg Registration) (bool, error) {
	changed := false
	// A condition that cannot be checked keeps nothing from the others.
	var failed []error
	for altIdx, cond := range reg.Conditions {
		ok, err := authorizeSourceRead(ctx, s, reg, cond.Kind)
		if err != nil {
			failed = append(failed, err)
			continue
		}
		if !ok {
			return true, errors.Join(failed...)
		}
		switch cond.Kind {
		case "git_ref":
			ok, err = reconcileGitRefAlternative(s, ctx, reg, altIdx, cond)
		case "file_change":
			ok, err = reconcileFileChangeAlternative(s, ctx, reg, altIdx, cond)
		default:
			continue
		}
		if err != nil {
			failed = append(failed, err)
			continue
		}
		changed = changed || ok
		if ok && !reg.Lifecycle.Repeat {
			return true, errors.Join(failed...)
		}
	}
	if len(failed) == 0 && reg.Cursors[sourceStatusCursorKey] != "" {
		failed = append(failed, updateWatchCursor(s, ctx, reg.WatchID, sourceStatusCursorKey, ""))
	}
	return changed, errors.Join(failed...)
}

func reconcileGitRefAlternative(s *Store, ctx context.Context, reg Registration, altIdx int, cond awaitstore.Condition) (bool, error) {
	grant, ok := boundWatchRoot(reg.Authority, cond.Root)
	if !ok || grant.Path == "" {
		return true, markSourceWatchUnavailable(s, ctx, reg)
	}
	oid, exists, err := git.ResolveFullRef(ctx, grant.Path, cond.Ref)
	if err != nil {
		return handleSourceReadError(s, ctx, reg, cond.Kind, grant.Path, err)
	}
	if ok, err := authorizeSourceRead(ctx, s, reg, cond.Kind); !ok || err != nil {
		return true, err
	}
	curState := formatGitRefState(oid, exists)
	key := gitRefCursorKey(altIdx)
	prevState := reg.Cursors[key]
	if curState == prevState {
		return false, nil
	}
	beforeOID, _ := parseGitRefState(prevState)
	sample := beginSample(reg, altIdx)
	ev := map[string]any{
		"kind":       "git_ref",
		"root":       cond.Root,
		"ref":        cond.Ref,
		"before_oid": beforeOID,
		"after_oid":  oid,
		"deleted":    !exists,
	}
	return sample.commit(ctx, s, &MatchInput{
		SourceKind: "git_ref",
		Outcome:    awaitstore.OutcomeSatisfied,
		Evidence:   ev,
	}, map[string]string{key: curState})
}

//go:embed workspace_watches.sql
var workspaceWatchesSQL string
