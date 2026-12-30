package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/toolrejection"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// sessionRef identifies one provider connection within one scope.
type sessionRef struct {
	scope      string
	providerID string
}

type pooledSession struct {
	ProviderSession
	connectionFingerprint string
	// stop ends the session lifetime.
	stop context.CancelFunc
}

// ensureSession returns the pooled session for entry under scope, connecting if needed.
func (r *ConnectionPool) ensureSession(ctx context.Context, scope CallScope, entry MCPProviderEntry) (ProviderSession, error) {
	r.sessionMu.Lock()
	defer r.sessionMu.Unlock()

	ref := sessionRef{scope: scope.sessionKey(), providerID: entry.ID}
	entry = r.Credentials.stampRecipeCredential(entry)
	wantFingerprint, err := providerConnectionFingerprint(entry)
	if err != nil {
		return nil, err
	}

	r.mu.RLock()
	pooled, ok := r.sessions[ref]
	closed := r.closed
	r.mu.RUnlock()
	if ok && pooled.connectionFingerprint == wantFingerprint {
		return pooled, nil
	}
	if ok {
		r.closeSessionRef(ref)
	}
	if closed {
		return nil, errors.New("mcp registry is closed")
	}

	if err := r.Credentials.refreshHTTPAuth(ctx, entry); err != nil {
		return nil, err
	}

	// A local process shares the registry lifetime, while ctx bounds the handshake.
	lifetime, stop := context.WithCancel(r.lifeCtx)
	pooledEntry := &pooledSession{connectionFingerprint: wantFingerprint, stop: stop}
	authObserver := r.Credentials.httpStatusObserver(entry.ID)
	sess, err := r.connector.Connect(ctx, entry, ConnectOpts{
		ExtraEnv:          r.spawnEnv(entry),
		Roots:             r.rootsFor(scope),
		Lifetime:          lifetime,
		OnToolListChanged: r.Tools.toolListChangedNotifier(entry.ID),
		OnHTTPStatus:      authObserver,
	})
	if err != nil {
		stop()
		return nil, err
	}
	pooledEntry.ProviderSession = sess

	r.mu.Lock()
	if existing, raced := r.sessions[ref]; raced {
		// Keep the first concurrently published session.
		r.mu.Unlock()
		_ = sess.Close()
		stop()
		return existing, nil
	}
	if r.closed {
		r.mu.Unlock()
		_ = sess.Close()
		stop()
		return nil, errors.New("mcp registry is closed")
	}
	r.sessions[ref] = pooledEntry
	delete(r.Credentials.authRequired, entry.ID)
	r.mu.Unlock()
	return pooledEntry, nil
}

func providerConnectionFingerprint(entry MCPProviderEntry) (string, error) {
	raw, err := json.Marshal(entry)
	if err != nil {
		return "", fmt.Errorf("fingerprint mcp provider connection: %w", err)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

// rootsFor resolves project roots or device inspection roots.
func (r *ConnectionPool) rootsFor(scope CallScope) []string {
	if scope.isDevice() {
		return r.deviceProbeRoots()
	}
	return cleanRootPaths(scope.Roots)
}

// toolListChangedNotifier hands the session a callback for
// notifications/tools/list_changed.
func (r *ToolDiscovery) toolListChangedNotifier(providerID string) func() {
	return func() {
		select {
		case r.resync <- providerID:
		default:
			// A resync is already queued; the pending one will pick up this change too.
		}
	}
}

// drainResync handles tool-list changes outside the session reader.
func (r *ToolDiscovery) drainResync() {
	for {
		select {
		case <-r.Connections.lifeCtx.Done():
			return
		case providerID := <-r.resync:
			slog.Info("mcp server reported a tool-list change; re-syncing",
				"provider_id", providerID)
			if err := r.SyncTools(r.Connections.lifeCtx); err != nil {
				slog.Warn("mcp resync after tool-list change failed",
					"provider_id", providerID, "error", err)
			}
		}
	}
}

func (r *ConnectionPool) spawnEnv(entry MCPProviderEntry) []string {
	if strings.TrimSpace(entry.Command) != DistroCommandSelf {
		return nil
	}
	r.mu.RLock()
	token := r.apiToken
	r.mu.RUnlock()
	if token == "" {
		return nil
	}
	return []string{"LYCAON_API_TOKEN=" + token}
}

// A late failure must not close a replacement connection.
func (r *ConnectionPool) evictDeadSession(scope CallScope, providerID string, failed ProviderSession, err error) {
	ref := sessionRef{scope: scope.sessionKey(), providerID: providerID}
	if transportDead(err) {
		r.closeMatchingSession(ref, failed)
		return
	}
	if r.Credentials.authRequiredNow(providerID) {
		r.sessionMu.Lock()
		defer r.sessionMu.Unlock()
		r.mu.RLock()
		current := r.sessions[ref]
		r.mu.RUnlock()
		if current == failed && r.Credentials.authRequiredNow(providerID) {
			r.closeProviderSessions(providerID)
		}
	}
}

// transportDead distinguishes closed transports from declared tool errors.
func transportDead(err error) bool {
	if err == nil || toolrejection.AsToolReject(err) != nil {
		return false
	}
	return errors.Is(err, sdkmcp.ErrConnectionClosed) ||
		errors.Is(err, sdkmcp.ErrSessionMissing) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, os.ErrClosed) ||
		errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET)
}

// closeSessionRef tears down one pooled session.
func (r *ConnectionPool) closeSessionRef(ref sessionRef) {
	r.closeMatchingSession(ref, nil)
}

func (r *ConnectionPool) closeMatchingSession(ref sessionRef, expected ProviderSession) {
	r.mu.Lock()
	pooled, ok := r.sessions[ref]
	if expected != nil && pooled != expected {
		r.mu.Unlock()
		return
	}
	delete(r.sessions, ref)
	r.mu.Unlock()
	if !ok || pooled == nil {
		return
	}
	if pooled.ProviderSession != nil {
		_ = pooled.ProviderSession.Close()
	}
	// Let graceful shutdown close the transport before cancellation.
	if pooled.stop != nil {
		pooled.stop()
	}
}

// closeProviderSessions tears down every scope's session for one provider.
func (r *ConnectionPool) closeProviderSessions(providerID string) {
	r.mu.RLock()
	refs := make([]sessionRef, 0)
	for ref := range r.sessions {
		if ref.providerID == providerID {
			refs = append(refs, ref)
		}
	}
	r.mu.RUnlock()
	for _, ref := range refs {
		r.closeSessionRef(ref)
	}
}

// CloseProjectSessions tears down every provider session for one project.
func (r *ConnectionPool) CloseProjectSessions(projectID string) {
	if r == nil {
		return
	}
	key := CallScope{ProjectID: projectID}.sessionKey()
	if key == deviceScopeKey {
		return
	}
	r.mu.RLock()
	refs := make([]sessionRef, 0)
	for ref := range r.sessions {
		if ref.scope == key {
			refs = append(refs, ref)
		}
	}
	r.mu.RUnlock()
	for _, ref := range refs {
		r.closeSessionRef(ref)
	}
}

// closeSessionsNotRunnable drops sessions absent from the runnable catalog.
func (r *ConnectionPool) closeSessionsNotRunnable(catalog []MergedMCPProviderEntry) {
	allowed := map[string]struct{}{}
	for _, s := range catalog {
		if s.Enabled {
			allowed[s.ID] = struct{}{}
		}
	}
	r.mu.RLock()
	refs := make([]sessionRef, 0)
	for ref := range r.sessions {
		if _, ok := allowed[ref.providerID]; !ok {
			refs = append(refs, ref)
		}
	}
	r.mu.RUnlock()
	for _, ref := range refs {
		r.closeSessionRef(ref)
	}
}

func (r *ConnectionPool) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	refs := make([]sessionRef, 0, len(r.sessions))
	for ref := range r.sessions {
		refs = append(refs, ref)
	}
	r.mu.Unlock()
	for _, ref := range refs {
		r.closeSessionRef(ref)
	}
	r.lifeCancel()
	return nil
}
