package repochange

import "context"

// RegisterCredentialObserver subscribes to consumer-only credential events
// routed from catalog boundary paths without invalidating source caches.
func RegisterCredentialObserver(obs Observer) func() { return credentialBus.register(obs) }

// notifyCredential publishes a credential-only event on the credential epoch
// sequence without advancing the shared source worktree epoch.
func notifyCredential(ctx context.Context, ev Event) { credentialBus.notify(ctx, ev) }

// CurrentCredentialEpochByKey returns the current credential-only generation
// for a pre-resolved physical key without performing filesystem I/O.
func CurrentCredentialEpochByKey(key string) Epoch { return credentialBus.epochs.current(key) }

// CredentialEpochCurrentByKey reports whether a pre-resolved physical key still
// has the supplied credential-only generation without performing filesystem I/O.
func CredentialEpochCurrentByKey(key string, epoch Epoch) bool {
	return key != "" && CurrentCredentialEpochByKey(key) == epoch
}

// CredentialPublicationAfterByKey returns the completion channel for a
// credential-only event publishing the generation immediately after prior.
func CredentialPublicationAfterByKey(key string, prior Epoch) <-chan struct{} {
	return credentialBus.epochs.publicationAfter(key, prior)
}
