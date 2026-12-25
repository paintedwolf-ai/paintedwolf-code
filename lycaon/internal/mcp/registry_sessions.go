package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"syscall"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// sessionRef identifies one provider connection within one scope.
type sessionRef struct {
	scope      string
	providerID string
}

type pooledSession struct {
	sess                  ProviderSession
	connectionFingerprint string
	// stop ends the session lifetime.
	stop context.CancelFunc
}

// errPoolClosed reports a pool that makes no more connections.
var errPoolClosed = errors.New("mcp registry is closed")

// connectAttempt is the one connection the pool is making. Whoever closes
// sessions withdraws a matching attempt too, so it is not pooled afterwards.
type connectAttempt struct {
	ref       sessionRef
	withdrawn bool
}

// errProviderChanged reports an entry the catalog no longer holds in that form.
var errProviderChanged = errors.New("mcp provider was changed or removed")

// ensureSession returns the pooled session for entry under scope, connecting if
// needed. It connects only while the catalog still holds entry.
func (r *ConnectionPool) ensureSession(ctx context.Context, scope CallScope, entry MCPProviderEntry) (ProviderSession, error) {
	r.sessionMu.Lock()
	defer r.sessionMu.Unlock()

	ref := sessionRef{scope: scope.sessionKey(), providerID: entry.ID}
	stamped := r.Credentials.stampRecipeCredential(entry)
	wantFingerprint, err := providerConnectionFingerprint(stamped)
	if err != nil {
		return nil, err
	}

	r.mu.RLock()
	pooled, ok := r.sessions[ref]
	r.mu.RUnlock()
	if ok && pooled.connectionFingerprint == wantFingerprint {
		return pooled.sess, nil
	}
	if ok {
		r.closeSessionRef(ref)
	}
	for {
		sess, withdrawn, err := r.connect(ctx, scope, ref, entry, wantFingerprint)
		if !withdrawn {
			return sess, err
		}
	}
}

// connect makes and pools one session. withdrawn reports that the provider's
// sessions were closed meanwhile, so the catalog has to be asked again.
func (r *ConnectionPool) connect(ctx context.Context, scope CallScope, ref sessionRef, entry MCPProviderEntry, fingerprint string) (sess ProviderSession, withdrawn bool, err error) {
	// The attempt is announced before the catalog is read: a change is then
	// either seen here or withdraws the attempt.
	attempt := &connectAttempt{ref: ref}
	r.mu.Lock()
	closed := r.closed
	r.connecting = attempt
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.connecting = nil
		r.mu.Unlock()
	}()
	if closed {
		return nil, false, errPoolClosed
	}
	if err := r.verifyCurrent(ctx, scope, entry, fingerprint); err != nil {
		return nil, false, err
	}
	entry = r.Credentials.stampRecipeCredential(entry)
	if err := r.Credentials.refreshHTTPAuth(ctx, entry); err != nil {
		return nil, false, err
	}

	// A local process shares the registry lifetime, while ctx bounds the handshake.
	lifetime, stop := context.WithCancel(r.lifeCtx)
	sess, err = r.connector.Connect(ctx, entry, ConnectOpts{
		ExtraEnv:          r.spawnEnv(entry),
		Roots:             r.rootsFor(scope),
		Lifetime:          lifetime,
		OnToolListChanged: r.Tools.toolListChangedNotifier(entry.ID),
		OnHTTPStatus:      r.Credentials.httpStatusObserver(entry.ID),
	})
	if err != nil {
		stop()
		return nil, false, err
	}
	made := &pooledSession{sess: sess, stop: stop, connectionFingerprint: fingerprint}

	r.mu.Lock()
	closed, withdrawn = r.closed, attempt.withdrawn
	if !closed && !withdrawn {
		r.sessions[ref] = made
		delete(r.Credentials.authRequired, entry.ID)
	}
	r.mu.Unlock()
	if !closed && !withdrawn {
		return sess, false, nil
	}
	_ = made.sess.Close()
	made.stop()
	if closed {
		return nil, false, errPoolClosed
	}
	return nil, true, nil
}

// verifyCurrent refuses an entry the catalog no longer holds for scope.
func (r *ConnectionPool) verifyCurrent(ctx context.Context, scope CallScope, entry MCPProviderEntry, fingerprint string) error {
	current, err := r.Catalog.resolveForInspection(ctx, scope, entry.ID)
	if err != nil {
		return fmt.Errorf("%w: %w", errProviderChanged, err)
	}
	got, err := providerConnectionFingerprint(r.Credentials.stampRecipeCredential(current))
	if err != nil {
		return err
	}
	if got != fingerprint {
		return errProviderChanged
	}
	return nil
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

// evictDeadSession drops a session closed by a known transport error, or every
// pooled session for a provider that just rejected its bearer with 401/403.
// httpStatusObserver has already marked authRequired during the failing round
// trip, so the next ensureSession re-authenticates rather than replaying the
// stale bearer. Eviction spans every scope because the bearer is provider-wide.
func (r *ConnectionPool) evictDeadSession(scope CallScope, providerID string, err error) {
	switch {
	case transportDead(err):
		slog.Warn("mcp session transport closed; evicting so the next call reconnects",
			"provider_id", providerID, "error", err)
		r.closeSessionRef(sessionRef{scope: scope.sessionKey(), providerID: providerID})
	case r.Credentials.authRequiredNow(providerID):
		slog.Warn("mcp provider rejected its bearer with 401/403; evicting pooled sessions so the next call re-authenticates",
			"provider_id", providerID, "error", err)
		r.closeProviderSessions(providerID)
	}
}

// transportDead distinguishes closed transports from declared tool errors.
func transportDead(err error) bool {
	if err == nil || toolrejection.AsToolReject(err) != nil {
		return false
	}
	return errors.Is(err, sdkmcp.ErrConnectionClosed) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, os.ErrClosed) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET)
}

// closeSessionRef tears down one pooled session.
func (r *ConnectionPool) closeSessionRef(ref sessionRef) {
	r.mu.Lock()
	pooled, ok := r.sessions[ref]
	delete(r.sessions, ref)
	r.mu.Unlock()
	if !ok || pooled == nil {
		return
	}
	if pooled.sess != nil {
		_ = pooled.sess.Close()
	}
	// Let graceful shutdown close the transport before cancellation.
	if pooled.stop != nil {
		pooled.stop()
	}
}

// closeSessions tears down every pooled session that matches and withdraws a
// matching connection still being made.
func (r *ConnectionPool) closeSessions(match func(sessionRef) bool) {
	r.mu.Lock()
	if r.connecting != nil && match(r.connecting.ref) {
		r.connecting.withdrawn = true
	}
	refs := make([]sessionRef, 0, len(r.sessions))
	for ref := range r.sessions {
		if match(ref) {
			refs = append(refs, ref)
		}
	}
	r.mu.Unlock()
	for _, ref := range refs {
		r.closeSessionRef(ref)
	}
}

// closeProviderSessions tears down every scope's session for one provider.
func (r *ConnectionPool) closeProviderSessions(providerID string) {
	r.closeSessions(func(ref sessionRef) bool { return ref.providerID == providerID })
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
	r.closeSessions(func(ref sessionRef) bool { return ref.scope == key })
}

// closeSessionsNotRunnable drops sessions absent from the runnable catalog.
func (r *ConnectionPool) closeSessionsNotRunnable(catalog []MergedMCPProviderEntry) {
	allowed := map[string]struct{}{}
	for _, s := range catalog {
		if s.Enabled {
			allowed[s.ID] = struct{}{}
		}
	}
	r.closeSessions(func(ref sessionRef) bool {
		_, ok := allowed[ref.providerID]
		return !ok
	})
}

// Close ends every session. A local server that does not end by itself is killed when ctx ends.
func (r *ConnectionPool) Close(ctx context.Context) error {
	defer context.AfterFunc(ctx, r.lifeCancel)()
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	r.mu.Unlock()
	r.closeSessions(func(sessionRef) bool { return true })
	r.lifeCancel()
	return nil
}
