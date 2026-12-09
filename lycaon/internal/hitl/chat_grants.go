package hitl

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/lycaon/lycaon/internal/timelayout"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ChatGrant is one approval delta whose authority lasts for its chat.
type ChatGrant struct {
	ChatSessionID string
	ID            string
	CheckpointID  string
	Delta         ApprovalAuthorityDelta
	// ExpiresAt is fixed when the approval commits; nil lasts for the chat.
	ExpiresAt *time.Time
	// authorityFormat marks Delta as the display of native authority.
	authorityFormat string
	authority       []ApprovalAuthorityDelta
}

// ChatLifetime reports the chat a delta's authority lasts for and the id
// Saved approvals revokes it by. Current-action, project, and device authority
// are not chat grants.
func (d ApprovalAuthorityDelta) ChatLifetime() (chat, id string, ok bool) {
	switch d.Kind {
	case AuthoritySocketChat, AuthorityDirectIPChat, AuthorityWriteRootChat,
		AuthorityReadPathChat, AuthorityLocalListenChat, AuthorityLoopbackConnectChat:
		if d.Grant != nil {
			chat, id = d.ChatSession(), d.Grant.ID
		}
	case AuthorityGenericGrant, AuthorityGrantedPath:
		if d.Grant != nil && d.Grant.Scope == ApprovalGrantScopeChat {
			chat, id = firstNonEmpty(d.Grant.ChatSessionID, d.ChatSession()), d.Grant.ID
		}
	case AuthorityAskQuiet:
		if d.AskQuiet != nil {
			chat, id = d.ChatSession(), d.AskQuiet.ID
		}
	case AuthorityCurrentAction, AuthoritySocketPermit, AuthorityDirectIPPermit, AuthorityControlPlanePermit, AuthorityTrustDestination:
	}
	chat, id = strings.TrimSpace(chat), strings.TrimSpace(id)
	return chat, id, chat != "" && id != ""
}

// chatExpiry fixes a delta's relative lifetime to an instant at approval.
func (d ApprovalAuthorityDelta) chatExpiry(approvedAt time.Time) *time.Time {
	var expires *time.Time
	if d.Grant != nil {
		expires = d.Grant.ResolveExpiry(approvedAt)
	}
	if d.TTLSeconds > 0 {
		ttl := approvedAt.UTC().Add(time.Duration(d.TTLSeconds) * time.Second)
		if expires == nil || ttl.Before(*expires) {
			expires = &ttl
		}
	}
	return expires
}

// rebased returns the delta with its remaining lifetime at now, or false when
// it has expired.
func (g ChatGrant) rebased(now time.Time) (ApprovalAuthorityDelta, bool) {
	delta := g.Delta
	if g.ExpiresAt == nil {
		return delta, true
	}
	remaining := g.ExpiresAt.Sub(now)
	if remaining <= 0 {
		return delta, false
	}
	seconds := int(math.Ceil(remaining.Seconds()))
	if delta.TTLSeconds > 0 {
		delta.TTLSeconds = seconds
	}
	if delta.Grant != nil {
		grant := *delta.Grant
		if grant.TTLSeconds > 0 {
			grant.TTLSeconds = seconds
		}
		delta.Grant = &grant
	}
	return delta, true
}

// recordChatGrantsTx writes an option's chat grants in the approval's commit.
// A native grant row keeps the whole approved option's lossless projection
// beside the screened JSON copy of its own delta.
func recordChatGrantsTx(ctx context.Context, tx *sql.Tx, checkpointID string, option ApprovalOption, approved approvedAuthority, approvedAt time.Time) error {
	queries := db.New(tx)
	authority, err := approved.columns()
	if err != nil {
		return err
	}
	if len(approved.display.Authority) != len(option.Authority) {
		return fmt.Errorf("approved display does not match its authority")
	}
	for n, delta := range option.Authority {
		chat, id, ok := delta.ChatLifetime()
		if !ok {
			continue
		}
		raw, err := json.Marshal(approved.display.Authority[n])
		if err != nil {
			return fmt.Errorf("encode chat grant %s: %w", id, err)
		}
		var expiresAt sql.NullString
		if expires := delta.chatExpiry(approvedAt); expires != nil {
			expiresAt = db.NullString(timelayout.Format(*expires))
		}
		if err := queries.UpsertChatGrant(ctx, db.UpsertChatGrantParams{
			ChatSessionID: chat, ID: id, CheckpointID: checkpointID,
			DeltaJson: string(raw), CreatedAt: timelayout.Format(approvedAt), ExpiresAt: expiresAt,
			AuthorityFormat: authority.format, AuthorityDigest: authority.digest, AuthorityBody: authority.body,
		}); err != nil {
			return fmt.Errorf("record chat grant %s: %w", id, err)
		}
	}
	return nil
}

func (s *SQLStore) eachChatGrant(ctx context.Context, state toolcontract.ReviewStateAdmission, now time.Time, visit func(ChatGrant) error) error {
	err := s.withAuthoritySnapshot(ctx, func(snapshot authoritySnapshot) error {
		return snapshot.queries.ScanChatGrants(ctx, func(row db.ListChatGrantsRow) error {
			grant := ChatGrant{ChatSessionID: row.ChatSessionID, ID: row.ID, CheckpointID: row.CheckpointID, authorityFormat: row.AuthorityFormat}
			if err := json.Unmarshal([]byte(row.DeltaJson), &grant.Delta); err != nil {
				return fmt.Errorf("decode chat grant %s: %w", row.ID, err)
			}
			for _, target := range grant.Delta.Sockets {
				if err := target.Binding.ValidateShape(); err != nil {
					return fmt.Errorf("decode chat grant %s: %w", row.ID, err)
				}
			}
			if grant.Delta.Grant != nil {
				if grant.Delta.Grant.Predicate.Category == ApprovalGrantCategorySocketPath || grant.Delta.Grant.Predicate.Socket != nil {
					if err := grant.Delta.Grant.Binding.ValidateShape(); err != nil {
						return fmt.Errorf("decode chat grant %s: %w", row.ID, err)
					}
					if grant.Delta.Grant.Predicate.Socket != nil {
						for _, target := range grant.Delta.Grant.Predicate.Socket.Targets {
							if err := target.Binding.ValidateShape(); err != nil {
								return fmt.Errorf("decode chat grant %s: %w", row.ID, err)
							}
						}
					}
				}
				if err := ValidateElevatedEffects(grant.Delta.Grant.ElevatedEffects); err != nil {
					return fmt.Errorf("decode chat grant %s: %w", row.ID, err)
				}
			}
			if grant.Delta.AskQuiet != nil {
				if err := ValidateElevatedEffects(grant.Delta.AskQuiet.ElevatedEffects); err != nil {
					return fmt.Errorf("decode chat quiet %s: %w", row.ID, err)
				}
			}
			if row.ExpiresAt.Valid {
				expires, err := db.ParseTime(row.ExpiresAt.String)
				if err != nil {
					return fmt.Errorf("decode chat grant %s expiry: %w", row.ID, err)
				}
				grant.ExpiresAt = &expires
			}
			if grant.ExpiresAt == nil || grant.ExpiresAt.After(now) {
				if grant.authorityFormat != "" {
					authority, release, err := snapshot.chatGrant(ctx, state, grant.ChatSessionID, grant.ID, grant.Delta)
					if err != nil {
						return err
					}
					defer release()
					grant.authority = authority
				}
				if err := visit(grant); err != nil {
					return err
				}
			}
			return nil
		})
	})
	if err != nil {
		return err
	}
	if err := s.queries.DeleteExpiredChatGrants(ctx, db.NullString(timelayout.Format(now))); err != nil {
		return fmt.Errorf("prune expired chat grants: %w", err)
	}
	return nil
}

func (s *SQLStore) recordChatGrant(ctx context.Context, params db.UpsertChatGrantParams) error {
	return s.queries.UpsertChatGrant(ctx, params)
}

func (s *SQLStore) forgetChatGrant(ctx context.Context, id string) (bool, error) {
	rows, err := s.queries.DeleteChatGrant(ctx, id)
	return rows > 0, err
}

type restoringChatGrantKey struct{}

// RestoringChatGrant marks replay of committed chat authority without new effects.
func RestoringChatGrant(ctx context.Context) bool {
	restoring, _ := ctx.Value(restoringChatGrantKey{}).(bool)
	return restoring
}

// WithRestoringChatGrant returns a context marked as replaying committed chat grants.
func WithRestoringChatGrant(ctx context.Context) context.Context {
	return context.WithValue(ctx, restoringChatGrantKey{}, true)
}

// RestoreChatGrants replays each chat's live approvals into the runtime
// stores at boot. Object-bound socket intent remains unavailable when its live
// reference is gone; restoring it never reopens a pathname.
func (m *ApprovalAuthority) RestoreChatGrants(ctx context.Context) error {
	release := m.LockApprovalAuthority()
	defer release()
	now := time.Now().UTC()
	return m.store.eachChatGrant(ctx, m.nativeAdmission, now, func(grant ChatGrant) error {
		return m.restoreChatGrant(ctx, grant, now)
	})
}

func (m *ApprovalAuthority) restoreChatGrant(ctx context.Context, grant ChatGrant, now time.Time) error {
	authority := grant.authority
	if authority == nil {
		authority = []ApprovalAuthorityDelta{grant.Delta}
	}
	if grant.authorityFormat != "" {
		release, err := reserveAuthorityCopy(ctx, m.nativeAdmission, authority)
		if err != nil {
			return err
		}
		defer release()
	}
	option := ApprovalOption{Authority: make([]ApprovalAuthorityDelta, 0, len(authority))}
	for _, delta := range authority {
		member := grant
		member.Delta = delta
		rebased, live := member.rebased(now)
		if !live {
			return nil
		}
		option.Authority = append(option.Authority, rebased)
	}
	for _, delta := range option.Authority {
		var targets []ApprovalSocketTarget
		switch {
		case delta.Kind == AuthoritySocketChat:
			targets = delta.Sockets
		case delta.Kind == AuthorityGenericGrant && delta.Grant != nil && delta.Grant.Predicate.Socket != nil:
			targets = delta.Grant.Predicate.Socket.Targets
		default:
			continue
		}
		unavailable := socketref.Platform().Command == socketref.NoRealization && socketref.Platform().Native == socketref.NoRealization
		for _, target := range targets {
			if confine.RevalidateSocketGrant(confine.SocketGrant{ApprovedPath: target.ApprovedPath, ResolvedPath: target.ResolvedPath, Binding: target.Binding}) != nil {
				unavailable = true
			}
		}
		if unavailable {
			restorer, ok := m.authorityInstaller.(unavailableSocketIntentRestorer)
			if !ok {
				return fmt.Errorf("saved socket intent restoration is not configured")
			}
			grant.Delta = delta
			return restorer.RestoreUnavailableSocketIntent(ctx, grant)
		}
	}
	if _, err := m.authorityInstaller.InstallApprovalOption(context.WithValue(ctx, restoringChatGrantKey{}, true), grant.CheckpointID, option); err != nil {
		slog.WarnContext(ctx, "chat grant no longer installs", "chat_session_id", grant.ChatSessionID, "grant_id", grant.ID, "error", err)
		if _, forgetErr := m.store.forgetChatGrant(ctx, grant.ID); forgetErr != nil {
			return forgetErr
		}
	}
	return nil
}

// RecordChatGrant persists a chat-scoped generic grant outside a checkpoint
// commit (such as a prompt-reference attachment or an auto-granted path lease).
func (m *ApprovalAuthority) RecordChatGrant(ctx context.Context, checkpointID string, grant ApprovalGrant) error {
	if m == nil || m.store == nil {
		return nil
	}
	if grant.Scope != ApprovalGrantScopeChat || strings.TrimSpace(grant.ChatSessionID) == "" || strings.TrimSpace(grant.ID) == "" {
		return fmt.Errorf("chat grant identity is incomplete")
	}
	delta := ApprovalAuthorityDelta{Kind: AuthorityGenericGrant, Grant: &grant}
	raw, err := json.Marshal(delta)
	if err != nil {
		return fmt.Errorf("encode chat grant %s: %w", grant.ID, err)
	}
	now := grant.GrantedAt.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var expiresAt sql.NullString
	if expires := delta.chatExpiry(now); expires != nil {
		expiresAt = db.NullString(timelayout.Format(*expires))
	}
	return m.store.recordChatGrant(ctx, db.UpsertChatGrantParams{
		ChatSessionID: strings.TrimSpace(grant.ChatSessionID),
		ID:            strings.TrimSpace(grant.ID),
		CheckpointID:  strings.TrimSpace(checkpointID),
		DeltaJson:     string(raw),
		CreatedAt:     timelayout.Format(now),
		ExpiresAt:     expiresAt,
	})
}

// ForgetChatGrant removes a revoked chat grant from the ledger.
func (m *ApprovalAuthority) ForgetChatGrant(ctx context.Context, id string) (bool, error) {
	return m.store.forgetChatGrant(ctx, strings.TrimSpace(id))
}

// LockApprovalAuthority serializes install-and-seal with saved authority revocation.
func (m *ApprovalAuthority) LockApprovalAuthority() func() {
	m.authorityMutation.Lock()
	return m.authorityMutation.Unlock
}
