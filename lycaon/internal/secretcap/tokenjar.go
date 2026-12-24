package secretcap

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

const tokenJarPurpose = "HTTP token jar"

// TokenJarRequest identifies the jar one HTTP exchange opens.
type TokenJarRequest struct {
	ProjectID, ChatSessionID, SessionID, OperationID, Name string
}

// Token is one captured credential and the service that issued it.
type Token struct {
	Value string `json:"value"`
	// Origin is the destination identity of the response that carried the
	// token; placement anywhere else is a disclosure the secret screen decides.
	Origin string `json:"origin"`
	// OriginLabel is the presentation form of Origin.
	OriginLabel string `json:"origin_label"`
}

// TokenJar holds the tokens an HTTP session captured, each bound to its issuer.
type TokenJar struct {
	Name      string
	Reference string
	Tokens    map[string]Token
	changes   map[string]Token
	id        string
	request   TokenJarRequest
	issuer    *Jars
}

// Names returns the held token names in no particular order.
func (j *TokenJar) Names() []string {
	if j == nil || len(j.Tokens) == 0 {
		return nil
	}
	names := make([]string, 0, len(j.Tokens))
	for name := range j.Tokens {
		names = append(names, name)
	}
	return names
}

// Values returns the held token values in no particular order.
func (j *TokenJar) Values() []string {
	if j == nil || len(j.Tokens) == 0 {
		return nil
	}
	vals := make([]string, 0, len(j.Tokens))
	for _, token := range j.Tokens {
		vals = append(vals, token.Value)
	}
	return vals
}

// Lookup returns the token held under name.
func (j *TokenJar) Lookup(name string) (Token, bool) {
	if j == nil || j.Tokens == nil {
		return Token{}, false
	}
	token, ok := j.Tokens[name]
	return token, ok
}

// Set holds token under name.
func (j *TokenJar) Set(name string, token Token) {
	if j.Tokens == nil {
		j.Tokens = make(map[string]Token)
	}
	if j.changes == nil {
		j.changes = make(map[string]Token)
	}
	j.changes[name] = token
	j.Tokens[name] = token
}

// OpenTokenJar loads the chat-visible jar and registers its values for screening.
// An absent jar starts empty in memory.
func (s *Jars) OpenTokenJar(ctx context.Context, req TokenJarRequest) (*TokenJar, error) {
	req = normalizeTokenJarRequest(req)
	if !validJarName(req.Name) || req.ProjectID == "" || req.ChatSessionID == "" || req.SessionID == "" || req.OperationID == "" {
		return nil, ErrInvalidPut
	}
	s.repository.mutationMu.Lock()
	defer s.repository.mutationMu.Unlock()

	row, found, err := s.jarRow(ctx, OriginTokenJar, req.ProjectID, req.ChatSessionID, req.Name)
	if err != nil {
		return nil, err
	}
	jar := &TokenJar{Name: req.Name, Tokens: make(map[string]Token), request: req, issuer: s}
	if !found {
		return jar, nil
	}
	if err := s.jarAccess(row, OriginTokenJar, ErrInvalidPut, req.ProjectID, req.ChatSessionID); err != nil {
		return nil, err
	}
	jar.id, jar.Reference = row.ID, secretmatch.ReferenceToken(row.ID)
	access := ResolveContext{ProjectID: req.ProjectID, ChatSessionID: req.ChatSessionID, SessionID: req.SessionID, ToolName: jarTool}
	current, tokens, err := s.tokenJarCurrent(ctx, row.ID)
	if err != nil {
		s.repository.recordUse(ctx, row.ID, current.Version, UseUnavailable, access)
		return nil, err
	}
	jar.Tokens = tokens
	s.repository.recordUse(ctx, row.ID, current.Version, UseResolved, access)
	s.rememberJarValues(req.ChatSessionID, "token", row.ID, jar.Values())
	return jar, nil
}

func (s *Jars) tokenJarCurrent(ctx context.Context, id string) (db.ManagedSecretVersions, map[string]Token, error) {
	current, found, err := s.repository.currentVersion(ctx, id)
	if err != nil {
		return current, nil, err
	}
	if !found {
		return current, nil, ErrValueMissing
	}
	entry, ok := s.repository.values.get(current.ID)
	if !ok {
		return current, nil, ErrValueMissing
	}
	tokens, err := decodeTokenJar(entry.Value)
	return current, tokens, err
}

func decodeTokenJar(value string) (map[string]Token, error) {
	var tokens map[string]Token
	if err := json.Unmarshal([]byte(value), &tokens); err != nil || tokens == nil {
		return nil, fmt.Errorf("%w: stored token jar is unreadable", ErrValueMissing)
	}
	return tokens, nil
}

// SaveTokenJar commits token changes and saves the operation receipt.
func (s *Jars) SaveTokenJar(ctx context.Context, req TokenJarRequest, jar *TokenJar) (*Metadata, error) {
	if jar == nil {
		return nil, nil
	}
	req = normalizeTokenJarRequest(req)
	if jar.issuer != s || jar.request != req || jar.Tokens == nil {
		return nil, ErrInvalidPut
	}
	if len(jar.changes) == 0 {
		return nil, nil
	}
	defer s.repository.invalidateScreening(ctx, req.ProjectID)
	s.repository.mutationMu.Lock()
	defer s.repository.mutationMu.Unlock()

	s.rememberJarValues(req.ChatSessionID, "token", jar.id, jar.Values())
	if meta, found, err := s.tokenJarSavedOperation(ctx, req, jar); found || err != nil {
		return meta, err
	}
	row, found, err := s.tokenJarSaveTarget(ctx, req, jar)
	if err != nil {
		return nil, err
	}
	var current db.ManagedSecretVersions
	merged := jar.changes
	if found {
		current, merged, err = s.tokenJarCurrent(ctx, row.ID)
		if err != nil {
			return nil, err
		}
		maps.Copy(merged, jar.changes)
	}
	encoded, err := json.Marshal(merged)
	if err != nil {
		return nil, err
	}
	if err := validateValue(string(encoded)); err != nil {
		return nil, err
	}
	if !found {
		return s.createTokenJar(ctx, req, jar, string(encoded))
	}
	record := s.tokenJarSaveRecorder(ctx, req, row.ID)
	err = s.repository.replaceOnto(ctx, row, current, true, CustodyHost, string(encoded), record)
	if err != nil {
		return nil, err
	}
	s.repository.screeningGeneration.Add(1)
	jar.id, jar.Reference = row.ID, secretmatch.ReferenceToken(row.ID)
	meta, err := s.repository.metadataRow(ctx, row)
	return &meta, err
}

func (s *Jars) createTokenJar(ctx context.Context, req TokenJarRequest, jar *TokenJar, serialized string) (*Metadata, error) {
	id := uuid.NewString()
	put := PutRequest{
		ProjectID: req.ProjectID, ChatSessionID: req.ChatSessionID, SessionID: req.SessionID,
		OperationID: req.OperationID, Name: req.Name, Purpose: tokenJarPurpose, Scope: ScopeChat,
		Origin: OriginTokenJar, Value: serialized,
	}
	if err := validatePut(put); err != nil {
		return nil, err
	}
	if err := s.repository.createWithFirstVersion(ctx, id, put, s.repository.now().UTC(), s.tokenJarSaveRecorder(ctx, req, id)); err != nil {
		return nil, err
	}
	s.repository.screeningGeneration.Add(1)
	jar.id, jar.Reference = id, secretmatch.ReferenceToken(id)
	row, err := s.repository.queries.GetManagedSecret(ctx, id)
	if err != nil {
		return nil, err
	}
	meta, err := s.repository.metadataRow(ctx, row)
	return &meta, err
}

func (s *Jars) tokenJarSaveRecorder(ctx context.Context, req TokenJarRequest, secretID string) func(*db.Queries) error {
	return func(q *db.Queries) error {
		return q.CreateTokenJarSave(ctx, db.CreateTokenJarSaveParams{
			ProjectID: req.ProjectID, ChatSessionID: req.ChatSessionID, SessionID: req.SessionID,
			OperationID: req.OperationID, Name: req.Name,
			SecretID: nullable(secretID),
		})
	}
}

func (s *Jars) tokenJarSavedOperation(ctx context.Context, req TokenJarRequest, jar *TokenJar) (*Metadata, bool, error) {
	save, err := s.repository.queries.GetTokenJarSave(ctx, db.GetTokenJarSaveParams{
		ProjectID: req.ProjectID, SessionID: req.SessionID, OperationID: req.OperationID,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if save.ChatSessionID != req.ChatSessionID || save.Name != req.Name ||
		(save.SecretID.Valid && jar.id != "" && jar.id != save.SecretID.String) {
		return nil, true, ErrInvalidPut
	}
	if !save.SecretID.Valid || save.SecretID.String == "" {
		return nil, true, nil
	}
	row, err := s.repository.rowForReference(ctx, secretmatch.ReferenceToken(save.SecretID.String))
	if err != nil {
		return nil, true, err
	}
	if err := s.jarAccess(row, OriginTokenJar, ErrInvalidPut, req.ProjectID, req.ChatSessionID); err != nil {
		return nil, true, err
	}
	jar.id, jar.Reference = row.ID, secretmatch.ReferenceToken(row.ID)
	meta, err := s.repository.metadataRow(ctx, row)
	return &meta, true, err
}

func (s *Jars) tokenJarSaveTarget(ctx context.Context, req TokenJarRequest, jar *TokenJar) (db.ManagedSecrets, bool, error) {
	var row db.ManagedSecrets
	var found bool
	var err error
	if jar.id == "" {
		row, found, err = s.jarRow(ctx, OriginTokenJar, req.ProjectID, req.ChatSessionID, req.Name)
		found = found && row.Scope == ScopeChat
	} else {
		row, err = s.repository.rowForReference(ctx, secretmatch.ReferenceToken(jar.id))
		found = err == nil
	}
	if err == nil && found {
		err = s.jarAccess(row, OriginTokenJar, ErrInvalidPut, req.ProjectID, req.ChatSessionID)
	}
	return row, found, err
}

func normalizeTokenJarRequest(req TokenJarRequest) TokenJarRequest {
	req.ProjectID = strings.TrimSpace(req.ProjectID)
	req.ChatSessionID = strings.TrimSpace(req.ChatSessionID)
	req.SessionID = strings.TrimSpace(req.SessionID)
	req.OperationID = strings.TrimSpace(req.OperationID)
	req.Name = strings.TrimSpace(req.Name)
	return req
}
