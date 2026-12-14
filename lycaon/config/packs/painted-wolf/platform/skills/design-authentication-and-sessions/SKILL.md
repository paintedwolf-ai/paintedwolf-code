---
name: design-authentication-and-sessions
description: Design or change sign-in, identity provider callbacks, session cookies, logout, account recovery and revocation.
---

# Design authentication and sessions

Use this when establishing, renewing or ending identity. If the question is what a signed-in caller may do to a record, follow the resource policy in `secure-a-feature`.

1. Locate the provider configuration and the handler for the transition.{% if profile_has_command %} In `command`, try `rg -n -m 3 'signIn|signOut|session' src/` within the affected package.{% endif %} Identify the component that owns identity and the one that enforces the session.
2. Record the previous state, required proof, new state and what must stop working. Example — after switching accounts, cached private views and active subscriptions must belong to the new account.
3. Choose the relevant transition below.{% if profile_has_skills_read %} Read its path with `skills_read` using `need` = `design-authentication-and-sessions` and `resource` = the linked path.{% endif %}
4. Use the established provider or framework flow. If its guarantees are unknown, preserve the current boundary and identify the missing configuration or evidence.
5. Report the transition, successful proof, rejected or expired proof, and any remaining session lifetime.

## Procedures

- [Identity sources, federation and account linking](references/choose_an_identity_model.md)
- [Renewal, expiry and revocation](references/manage_session_lifecycle.md)
- [Cookies, browser requests and redirects](references/protect_browser_sessions.md)
- [Account recovery and factor changes](references/protect_account_recovery.md)
- [Abuse controls and monitoring](references/prevent_authentication_abuse.md)
