package secretcap

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

const maxAlternativeSecretVariables = 16

// VariableInvalidError reports an invalid or already-held secret variable name.
type VariableInvalidError struct {
	Variable string
	Reason   string
	Holder   string
}

func (e *VariableInvalidError) Error() string {
	if e.Reason != "" {
		return e.Reason
	}
	return fmt.Sprintf("invalid secret variable %q", e.Variable)
}

func (e *VariableInvalidError) Unwrap() error { return ErrInvalidVariable }

// SecretBinding describes one variable visible to a chat.
type SecretBinding struct {
	Variable  string
	Reference string
	ID        string
	Name      string
	Scope     string
	Usable    bool
}

func isJarOrigin(origin string) bool {
	return origin == OriginCookieJar || origin == OriginTokenJar
}

func scopeVariables(ctx context.Context, q *db.Queries, projectID, scope, chatSessionID string) (map[string]string, error) {
	occupied := map[string]string{}
	if scope == ScopeProject {
		rows, err := q.ListProjectScopeSecretVariables(ctx, projectID)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			occupied[r.Variable] = r.Name
		}
		return occupied, nil
	}
	rows, err := q.ListChatScopeSecretVariables(ctx, db.ListChatScopeSecretVariablesParams{
		ProjectID:     projectID,
		ChatSessionID: nullable(chatSessionID),
	})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		occupied[r.Variable] = r.Name
	}
	return occupied, nil
}

// SetBaseEnvChecker configures an optional predicate reporting whether a
// variable name is present in the host's base launch environment.
func (s *Service) SetBaseEnvChecker(fn func(string) bool) {
	if s == nil {
		return
	}
	s.repository.baseEnvKey = fn
}

func (s *repository) resolveVariableForCreate(ctx context.Context, req PutRequest) (string, error) {
	if isJarOrigin(req.Origin) {
		return "", nil
	}
	occupied, err := scopeVariables(ctx, s.queries, req.ProjectID, req.Scope, req.ChatSessionID)
	if err != nil {
		return "", err
	}
	if req.Variable != "" {
		if reason, holder, ok := secretmatch.ValidateSecretVariableWithBaseEnv(req.Variable, s.baseEnvKey); !ok {
			return "", &VariableInvalidError{Variable: req.Variable, Reason: reason, Holder: holder}
		}
		if holderName, taken := occupied[req.Variable]; taken {
			return "", &VariableInvalidError{
				Variable: req.Variable,
				Reason:   fmt.Sprintf("variable %q is already held by %q in %s scope", req.Variable, holderName, req.Scope),
				Holder:   holderName,
			}
		}
		return req.Variable, nil
	}
	derived, _ := secretmatch.DeriveUniqueSecretVariableName(req.Name, func(cand string) bool {
		if s.baseEnvKey != nil && s.baseEnvKey(cand) {
			return true
		}
		_, taken := occupied[cand]
		return taken
	})
	return derived, nil
}

// CheckVariableAvailable validates an explicit variable name before prompting a
// person (e.g. ask_user). Empty variable is always allowed (derived at save).
func (s *Service) CheckVariableAvailable(ctx context.Context, projectID, chatSessionID, scope, variable string) error {
	variable = strings.TrimSpace(variable)
	if variable == "" {
		return nil
	}
	if reason, holder, ok := secretmatch.ValidateSecretVariableWithBaseEnv(variable, s.repository.baseEnvKey); !ok {
		return &VariableInvalidError{Variable: variable, Reason: reason, Holder: holder}
	}
	scope = strings.TrimSpace(scope)
	if scope == "" {
		scope = ScopeChat
	}
	occupied, err := scopeVariables(ctx, s.repository.queries, strings.TrimSpace(projectID), scope, strings.TrimSpace(chatSessionID))
	if err != nil {
		return err
	}
	if holderName, taken := occupied[variable]; taken {
		return &VariableInvalidError{
			Variable: variable,
			Reason:   fmt.Sprintf("variable %q is already held by %q in %s scope", variable, holderName, scope),
			Holder:   holderName,
		}
	}
	return nil
}

// ResolvableVariables returns all non-jar secret bindings visible to the chat,
// with chat scope shadowing project scope (including revoked/expired chat
// records shadowing live project records).
func (s *Service) ResolvableVariables(ctx context.Context, projectID, chatSessionID string) (map[string]SecretBinding, error) {
	projectID = strings.TrimSpace(projectID)
	chatSessionID = strings.TrimSpace(chatSessionID)
	rows, err := s.repository.queries.ListVisibleManagedSecrets(ctx, db.ListVisibleManagedSecretsParams{
		ProjectID:     projectID,
		ChatSessionID: nullable(chatSessionID),
	})
	if err != nil {
		return nil, err
	}
	now := s.repository.now()
	// ListVisibleManagedSecrets orders project rows before chat rows, so later
	// chat entries naturally shadow project entries of the same variable name.
	bindings := make(map[string]SecretBinding, len(rows))
	for _, row := range rows {
		if row.Variable == "" || isJarOrigin(row.Origin) {
			continue
		}
		usable := !row.RevokedAt.Valid && !agentUseEnded(row.AgentUseEndsAt, now)
		bindings[row.Variable] = SecretBinding{
			Variable:  row.Variable,
			Reference: secretmatch.ReferenceToken(row.ID),
			ID:        row.ID,
			Name:      row.Name,
			Scope:     row.Scope,
			Usable:    usable,
		}
	}
	return bindings, nil
}

// LiveVariableNames returns sorted usable variable names visible to the chat,
// capped at 16, along with the count of omitted names.
func (s *Service) LiveVariableNames(ctx context.Context, projectID, chatSessionID string) ([]string, int, error) {
	bindings, err := s.ResolvableVariables(ctx, projectID, chatSessionID)
	if err != nil {
		return nil, 0, err
	}
	names := make([]string, 0, len(bindings))
	for _, b := range bindings {
		if b.Usable {
			names = append(names, b.Variable)
		}
	}
	sort.Strings(names)
	if len(names) <= maxAlternativeSecretVariables {
		return names, 0, nil
	}
	return names[:maxAlternativeSecretVariables], len(names) - maxAlternativeSecretVariables, nil
}

// RevokeByVariable revokes the secret bound to variable in the chat's visible
// scope, applying the same chat-over-project shadowing as command binding.
func (s *Service) RevokeByVariable(ctx context.Context, projectID, chatSessionID, variable string) (Metadata, error) {
	variable = strings.TrimSpace(variable)
	if variable == "" || strings.HasPrefix(variable, "$") {
		return Metadata{}, &VariableInvalidError{
			Variable: variable,
			Reason:   "variable must be a bare shell identifier without a leading $",
		}
	}
	bindings, err := s.ResolvableVariables(ctx, projectID, chatSessionID)
	if err != nil {
		return Metadata{}, err
	}
	binding, ok := bindings[variable]
	if !ok {
		return Metadata{}, fmt.Errorf("%w: %s", ErrVariableUnset, variable)
	}
	return s.RevokeByAgent(ctx, projectID, chatSessionID, binding.Reference)
}

// errVariableHeld and errOperationHeld report a unique key another record
// already holds, read inside the insert's transaction.
var (
	errVariableHeld  = errors.New("variable is already held in this scope")
	errOperationHeld = errors.New("operation id is already recorded")
)

// claimUniqueKeys refuses an insert whose variable or operation id is held.
// The unique indexes stay as the backstop.
func claimUniqueKeys(ctx context.Context, q *db.Queries, req PutRequest) error {
	if req.Variable != "" {
		occupied, err := scopeVariables(ctx, q, req.ProjectID, req.Scope, req.ChatSessionID)
		if err != nil {
			return err
		}
		if _, held := occupied[req.Variable]; held {
			return errVariableHeld
		}
	}
	if req.OperationID != "" {
		if _, held, err := operationRow(ctx, q, req); err != nil {
			return err
		} else if held {
			return errOperationHeld
		}
	}
	return nil
}
