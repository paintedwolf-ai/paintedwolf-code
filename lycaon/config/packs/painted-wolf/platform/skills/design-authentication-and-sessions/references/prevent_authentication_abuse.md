# Bound authentication attempts without locking users out

1. Locate the cost or harm in the affected path: expensive verification, repeated messages, factor prompts or recovery load. Identify limits already applied by the identity provider, gateway and application. Record the layer that observes the relevant identity.
2. Choose controls for the exposure. Combine account and source signals where appropriate, allow for shared networks and bound expensive work before dispatch. Use the project's policy for delay, challenge and recovery. Avoid indefinite account suspension triggered solely by anonymous attempts.
3. For password enrollment, check the provider's password and compromised-credential policy. Keep raw passwords inside the trusted authentication component. For high-impact transitions, verify that any required additional factor or fresh proof is enforced by the authority.
4. Emit a bounded event for the decision with time, outcome, correlation ID and permitted subject identifier. Exclude credentials and recovery material. Identify the team or existing alert that consumes the event before adding notifications.
5. Exercise policy transitions using simulated time and isolated fixtures. Check a valid sign-in, the configured threshold, recovery after the waiting period and an unrelated user's access. Do not generate traffic against live accounts.

Example — a retry limit delays further recovery messages to one address. The public response stays consistent, the delivery count stops increasing and the account holder can still use an enrolled factor.
