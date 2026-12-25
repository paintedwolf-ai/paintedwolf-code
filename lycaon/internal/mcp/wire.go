package mcp

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

func (r *ProviderCatalog) wireProvider(ctx context.Context, s MergedMCPProviderEntry, view projectCatalogView) api.McpProvider {
	entry := api.McpProvider{
		ID:               s.ID,
		Enabled:          s.Enabled,
		Class:            api.McpProviderClass(s.Class()),
		ToolLoading:      s.NormalizedToolLoading(),
		ConnectionSource: string(s.ConnectionSource),
		Command:          s.Command,
		Args:             append([]string(nil), s.Args...),
		URL:              s.URL,
		EnvPresent:       len(s.Env) > 0,
		TokenPresent:     strings.TrimSpace(s.Token) != "",
		HeadersPresent:   len(s.Headers) > 0,
		SignInAddresses:  append([]string(nil), s.SignInAddresses...),
	}
	if tr, err := s.Transport(); err == nil {
		entry.Transport = string(tr)
	}

	r.mu.RLock()
	entry.Profiles = ProfilesForProvider(r.distro, s.ID)
	var lastError, failureAddress string
	if failed := r.Tools.syncErrors[s.ID]; failed != nil {
		lastError, failureAddress = failed.Code, failed.Address
	}
	synced := r.Tools.syncOK[s.ID]
	authNeeded := r.Credentials.authRequired[s.ID]
	toolCount := 0
	for _, ref := range r.Tools.toolRefs {
		if ref.ProviderID == s.ID {
			toolCount++
		}
	}
	r.mu.RUnlock()

	entry.SignedIn = r.Credentials.oauthStore.SignedIn(s.ID)
	entry.SignIn = r.Credentials.oauth.SignIn(ctx, s.ID)
	if entry.Enabled {
		entry.LastError = lastError
		entry.FailureAddress = failureAddress
	}
	if entry.Enabled || toolCount > 0 {
		entry.ToolCount = &toolCount
	}
	entry.Status = providerStatus(s, statusFacts{
		lastError:  lastError,
		synced:     synced,
		authNeeded: authNeeded,
		signedIn:   entry.SignedIn,
		toolCount:  toolCount,
	})
	if view.applies {
		if _, ok := view.overrides[s.ID]; ok {
			entry.Source = "override"
		} else {
			entry.Source = "default"
		}
	}
	if rec, ok := r.Credentials.recipes.Entry(s.Recipe); ok {
		entry.Recipe = rec.ID
		entry.Auth = api.McpRecipeAuth(rec.Auth)
		entry.CredentialLabel = rec.CredentialLabel
		entry.CredentialHint = rec.CredentialHint
		entry.DocsURL = rec.DocsURL
		entry.CredentialWire = recipeCredentialWire(rec)
		entry.CredentialHeader = rec.CredentialHeader
	} else if kind, ok := NormalizeCredentialWire(s.CredentialWire); ok && kind != CredentialWireBearer {
		entry.CredentialWire = api.McpCredentialWire(kind)
		entry.CredentialHeader = s.CredentialHeader
	}
	return entry
}

// authNeeded is the HTTP status the transport observed.
type statusFacts struct {
	lastError  string
	synced     bool
	authNeeded bool
	signedIn   bool
	toolCount  int
}

func providerStatus(s MergedMCPProviderEntry, f statusFacts) api.McpProviderStatus {
	if !s.Enabled {
		return api.McpStatusDisabled
	}
	if f.authNeeded && !f.signedIn && !s.HasStaticHTTPAuth() {
		return api.McpStatusNeedsAuth
	}
	if f.lastError != "" {
		if f.authNeeded {
			return api.McpStatusNeedsAuth
		}
		return api.McpStatusError
	}
	if f.synced || f.toolCount > 0 {
		return api.McpStatusReady
	}
	return api.McpStatusConnecting
}
