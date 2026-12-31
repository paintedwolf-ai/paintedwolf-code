# Track authority across session transitions

1. Build a transition table for the events this change affects. Use event, old authority, new authority, invalidation point and enforcement location. Include refresh credentials, live connections and caches where they extend access.
2. Establish fresh session state after authentication or privilege elevation using the framework's renewal mechanism. Carry forward only intentionally public pre-login state. Enforce expiration at the authority that accepts the credential.
3. Define the scope of logout, account disablement, role changes and credential resets from the project's policy. Identify what stops renewal and what rejects already issued credentials. For self-contained tokens, record the maximum remaining acceptance window. If immediate revocation is a requirement, verify an online decision or equivalent enforcement at each consumer.
4. {% if can_command_verify %}Run the documented session transition tests and pipe the output to `verify`.{% elif can_request_command_verify %}Use `request_tools(need="command")` before running the documented session transition tests.{% else %}Compare the old and new states in the session handler. Mark execution unverified.{% endif %} Include concurrent refresh and logout if both can run together. Confirm a late response cannot silently restore a revoked session.
5. Report the effective cutoff for each affected consumer. Distinguish clearing local state from server-side rejection.

Example — signing out on one device invalidates its server session and stops that device renewing access. A second device follows the documented per-device policy. If an existing stream remains authorized until reconnect, record that interval and compare it with the required cutoff.
