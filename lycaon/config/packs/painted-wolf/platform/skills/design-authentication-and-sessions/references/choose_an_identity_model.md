# Establish the identity authority

1. Trace one successful sign-in from the proof the client presents to the application principal. Identify whether the project delegates verification to an identity provider, a trusted gateway or its own framework. Document which path is reachable in the target environment.
2. Pick the project's supported client integration for the caller. Distinguish a person signing in from a service acting on its own behalf. For a gateway identity, verify that direct callers cannot supply the trusted attributes. For a federated flow, use the provider library's callback, request binding and token validation features.
3. Define which proof the receiving component accepts. Verify issuer, intended recipient, purpose and validity using the chosen integration. Preserve the distinction between identity claims and permission to call an API. If discovery or key lookup cannot establish trust, stop the transition.
4. Bind the local account to the provider's stable subject in its issuer scope. Require proof of the existing account before linking another identity. Keep membership and role assignment under the project's own policy.
5. Exercise an accepted identity, an identity outside the configured trust relationship and a failed callback. Confirm failures leave no new session or account binding. State any provider settings that were unavailable.

Example — two enterprise providers both present the same email address. An existing link to one provider grants no automatic link to the other. Check that the second login follows the explicit linking or enrollment policy.
