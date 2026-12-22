package app

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourceledger"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const defaultSourceChangesPageLimit = 500

// recordProviders is the single shared record-relation provider assembly used
// by BOTH ordinary managed database reads and watch evaluation, carrying live
// session scope, effective reach, withheld-field enforcement, and structured
// completeness tracking.
type recordProviders struct {
	Records     *recordrelations.Readers
	RootReaders func(rootKey string) *recordrelations.Readers

	mu         sync.Mutex
	incomplete []string
}

func (p *recordProviders) markIncomplete(reason string) {
	if p == nil || reason == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, existing := range p.incomplete {
		if existing == reason {
			return
		}
	}
	p.incomplete = append(p.incomplete, reason)
}

// IncompleteReasons returns any structured completeness gaps observed while
// serving rows from this provider assembly (e.g. paged ledger window truncation).
func (p *recordProviders) IncompleteReasons() []string {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.incomplete) == 0 {
		return nil
	}
	out := make([]string, len(p.incomplete))
	copy(out, p.incomplete)
	return out
}

// buildRecordProviders constructs the one authoritative record provider set
// backed by the owning host stores (messages+session_entries, findings,
// sourceledger, and gitexec) under the live session scope and effective reach.
// Relations whose owning providers are not wired on this host are left nil
// (explicitly withheld by recordsql rather than approximated).
func (b *serveBuilder) buildRecordProviders(
	sess *wire.Session,
	reach recordrelations.Reach,
	rootByKey map[string]projectroot.RootRef,
) *recordProviders {
	p := &recordProviders{}
	pageLimit := b.recordSourceChangesLimit
	if pageLimit <= 0 {
		pageLimit = defaultSourceChangesPageLimit
	}

	p.Records = &recordrelations.Readers{
		SharedFindings: func(ctx context.Context, _ recordrelations.Request) ([]recordrelations.SharedFindingsRow, error) {
			if b.storage.Database == nil || sess == nil || !reach.Kinds[recordrelations.CoordinationKind] {
				return nil, nil
			}
			rows, err := b.storage.Database.QueryContext(ctx,
				`SELECT id, agent, summary, body, ref, created_at FROM findings WHERE session_id = ?1 ORDER BY id ASC`,
				sess.ID,
			)
			if err != nil {
				return nil, err
			}
			defer func() { _ = rows.Close() }()
			var out []recordrelations.SharedFindingsRow
			for rows.Next() {
				var id int64
				var agent, summary, body, ref, createdAt string
				if err := rows.Scan(&id, &agent, &summary, &body, &ref, &createdAt); err != nil {
					return nil, err
				}
				aCopy := agent
				rCopy := ref
				out = append(out, recordrelations.SharedFindingsRow{
					FindingId: strconv.FormatInt(id, 10),
					Seq:       id,
					Agent:     &aCopy,
					Summary:   summary,
					Body:      body,
					Ref:       &rCopy,
					CreatedAt: createdAt,
				})
			}
			return out, rows.Err()
		},
		Messages: func(ctx context.Context, _ recordrelations.Request) ([]recordrelations.MessagesRow, error) {
			if b.storage.Database == nil || sess == nil || !reach.Kinds[recordrelations.SessionKind] {
				return nil, nil
			}
			// Join messages with session_entries: session_entries owns ord and
			// created_at; messages owns the distinct seq column and transcript
			// visibility (withholding internal entries).
			rows, err := b.storage.Database.QueryContext(ctx,
				`SELECT m.id, e.ord, m.role, m.kind, COALESCE(m.worker_job_id, ''), e.created_at, m.seq, m.content
				 FROM messages m
				 JOIN session_entries e ON e.id = m.entry_id
				 WHERE m.session_id = ?1 AND m.visibility = 'transcript'
				 ORDER BY e.ord ASC`,
				sess.ID,
			)
			if err != nil {
				return nil, err
			}
			defer func() { _ = rows.Close() }()
			var out []recordrelations.MessagesRow
			for rows.Next() {
				var id, role, kind, workerID, createdAt, content string
				var ord, seq int64
				if err := rows.Scan(&id, &ord, &role, &kind, &workerID, &createdAt, &seq, &content); err != nil {
					return nil, err
				}
				var kindPtr, workerPtr *string
				if kind != "" {
					k := kind
					kindPtr = &k
				}
				if workerID != "" {
					w := workerID
					workerPtr = &w
				}
				out = append(out, recordrelations.MessagesRow{
					MessageId: id,
					Ord:       ord,
					Role:      role,
					Kind:      kindPtr,
					WorkerId:  workerPtr,
					CreatedAt: createdAt,
					SourceSeq: seq,
					Body:      content,
				})
			}
			return out, rows.Err()
		},
		SourceChanges: func(ctx context.Context, _ recordrelations.Request) ([]recordrelations.SourceChangesRow, error) {
			if b.storage.SourceLedger == nil || b.storage.SourceLedger.Walk == nil || sess == nil || sess.ProjectID == "" || !reach.Kinds[recordrelations.RootKind] {
				return nil, nil
			}
			walkRes, err := b.storage.SourceLedger.Walk.QueryWalk(
				ctx,
				sess.ProjectID,
				sourceledger.Baseline{
					Kind:               sourceledger.BaselineSession,
					SessionID:          sess.ID,
					WithOutsideChanges: true,
				},
				pageLimit,
				0,
				sourceledger.CommitLens{},
			)
			if err != nil {
				return nil, err
			}
			if walkRes.NextBeforeOrdinal != 0 {
				p.markIncomplete("source_changes:paged_ledger_window_incomplete")
			}
			var out []recordrelations.SourceChangesRow
			for _, wf := range walkRes.Files {
				if wf.RootID != "" && len(reach.Topology.VisibleRoots) > 0 && !reach.Topology.VisibleRoots[wf.RootID] {
					continue
				}
				for _, eff := range wf.Effects {
					actor := eff.ActorLabel
					if actor == "" {
						actor = string(eff.Origin)
					}
					var rootPtr, causePtr, fromPathPtr, toolPtr, verPtr, parentVerPtr, workerPtr *string
					var turnPtr *int64
					if eff.RootID != "" {
						v := eff.RootID
						rootPtr = &v
					}
					if eff.Cause != "" {
						v := eff.Cause
						causePtr = &v
					}
					if eff.FromPath != "" {
						v := eff.FromPath
						fromPathPtr = &v
					}
					if eff.ToolName != "" {
						v := eff.ToolName
						toolPtr = &v
					}
					if eff.AfterVersionID != "" {
						v := eff.AfterVersionID
						verPtr = &v
					}
					if eff.BeforeVersionID != "" {
						v := eff.BeforeVersionID
						parentVerPtr = &v
					}
					if eff.JobID != "" {
						v := eff.JobID
						workerPtr = &v
					}
					if eff.Turn > 0 {
						t := int64(eff.Turn)
						turnPtr = &t
					}
					out = append(out, recordrelations.SourceChangesRow{
						Ordinal:         eff.Ordinal,
						RootId:          rootPtr,
						Path:            eff.Path,
						Actor:           actor,
						EffectKind:      string(eff.Op),
						Turn:            turnPtr,
						Tool:            toolPtr,
						Cause:           causePtr,
						FromPath:        fromPathPtr,
						VersionId:       verPtr,
						ParentVersionId: parentVerPtr,
						WorkerId:        workerPtr,
						Timestamp:       eff.TS.UTC().Format(time.RFC3339Nano),
					})
				}
			}
			return out, nil
		},
	}

	p.RootReaders = func(rootKey string) *recordrelations.Readers {
		ref, found := rootByKey[rootKey]
		if !found {
			return nil
		}
		return &recordrelations.Readers{
			GitRefs: func(ctx context.Context, _ recordrelations.Request) ([]recordrelations.GitRefsRow, error) {
				if sess == nil || ref.ID == "" || ref.Path == "" || !reach.Kinds[recordrelations.RootKind] {
					return nil, nil
				}
				if len(reach.Topology.VisibleRoots) > 0 && !reach.Topology.VisibleRoots[ref.ID] {
					return nil, nil
				}
				headRef := ""
				if headOut, code, err := gitexec.Run(ctx, ref.Path, []string{"symbolic-ref", "--quiet", "HEAD"}, gitexec.Opts{}); err == nil && code == 0 {
					headRef = strings.TrimSpace(string(headOut))
				}
				outBytes, code, err := gitexec.Run(ctx, ref.Path, []string{"for-each-ref", "--format=%(refname)\t%(objectname)", "refs/heads", "refs/tags", "refs/remotes"}, gitexec.Opts{})
				if err != nil || code != 0 {
					// Never convert a failed root read into successful empty data!
					p.markIncomplete("git_refs:root_read_failed")
					if err != nil {
						return nil, fmt.Errorf("git for-each-ref root %s: %w", ref.ID, err)
					}
					return nil, fmt.Errorf("git for-each-ref root %s exited %d: %s", ref.ID, code, strings.TrimSpace(string(outBytes)))
				}
				var out []recordrelations.GitRefsRow
				for _, line := range strings.Split(strings.TrimSpace(string(outBytes)), "\n") {
					if line == "" {
						continue
					}
					refName, sha, ok := strings.Cut(line, "\t")
					if !ok || refName == "" || sha == "" {
						continue
					}
					kind := "other"
					switch {
					case strings.HasPrefix(refName, "refs/heads/"):
						kind = "branch"
					case strings.HasPrefix(refName, "refs/tags/"):
						kind = "tag"
					case strings.HasPrefix(refName, "refs/remotes/"):
						kind = "remote"
					}
					var isHead int64
					if headRef != "" && refName == headRef {
						isHead = 1
					}
					out = append(out, recordrelations.GitRefsRow{
						Name:   refName,
						Kind:   kind,
						Sha:    sha,
						IsHead: isHead,
					})
				}
				return out, nil
			},
		}
	}

	return p
}
