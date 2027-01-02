# Keep recovery within the account's trust model

1. Identify what the user is replacing and what independent proof remains. Prefer the provider's recovery flow. If the user has lost every factor, follow the established escalation policy. Do not introduce a weaker alternate login.
2. Return a consistent public outcome for recovery requests regardless of account existence. Apply the project's delivery limits. Build recovery links from the configured public origin and keep proof values out of analytics, diagnostic events and referrers.
3. Bind the provider's expiring recovery grant to one account and purpose. Consume it atomically with the change or use the provider's equivalent operation. A rejected, expired or previously consumed grant must leave the account unchanged.
4. Require fresh proof for sensitive changes such as replacing an enrolled factor. Apply the account's session invalidation policy and notify the established contact through an independent channel where supported.
5. {% if can_command_verify %}Run the documented isolated account recovery tests and pipe the output to `verify`.{% elif can_request_command_verify %}Use `request_tools(need="command")` before running the documented isolated account recovery tests.{% else %}Inspect the recovery grant consumption path. Mark execution unverified.{% endif %} Cover success, expiry, repeated use and interrupted completion. Report what happened to existing sessions and enrolled factors. Never initiate recovery for an actual user as a test.

Example — two tabs try to finish the same reset. Exactly one change commits. The other tab receives a safe failure, and no second authenticated session appears.
