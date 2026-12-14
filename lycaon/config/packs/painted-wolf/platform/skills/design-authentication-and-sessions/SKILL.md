---
name: design-authentication-and-sessions
description: Design or change sign-in, identity provider callbacks, session cookies, logout, account recovery and revocation.
---

# Design authentication and sessions

Use this when establishing, renewing or ending identity. If the question is what a signed-in caller may do to a record, follow the resource policy in `secure-a-feature`.

1. Locate the provider configuration and the handler for the transition. {% if can_run.rg %}In `command`, use `rg -n -m 3 'signIn|signOut|session' src/` within the affected package.{% elif profile_can_request.command %}Use `request_tools(need="command")` to inspect the provider integration.{% else %}Use the supplied flow and flag missing provider settings.{% endif %} Identify the component that owns identity and the one that enforces the session.
2. Record the previous state, required proof, new state and what must stop working. Example — after switching accounts, cached private views and active subscriptions must belong to the new account.
3. {% if profile_has_skills_read %}Open the relevant link with `skills_read` using `need` = `design-authentication-and-sessions` and `resource` = its path.{% else %}Use the available evidence and flag any decision that needs more context.{% endif %}
4. {% if profile_command_mutation %}For authorized edits, use the established provider flow.{% else %}Describe the transition using existing provider facilities.{% endif %} Preserve the current boundary if provider guarantees are unknown.
5. Report the transition, successful proof, rejected or expired proof, and any remaining session lifetime.
{% if profile_has_skills_read %}
## Procedures

- [Identity sources, federation and account linking](references/choose_an_identity_model.md)
- [Renewal, expiry and revocation](references/manage_session_lifecycle.md)
- [Cookies, browser requests and redirects](references/protect_browser_sessions.md)
- [Account recovery and factor changes](references/protect_account_recovery.md)
- [Abuse controls and monitoring](references/prevent_authentication_abuse.md){% endif %}
