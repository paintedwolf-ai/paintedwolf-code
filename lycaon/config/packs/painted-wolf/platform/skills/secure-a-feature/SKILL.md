---
name: secure-a-feature
description: Enforce API permissions, tenant isolation, input limits and sensitive field handling when changing an endpoint, import, export or background job.
---

# Secure a feature

Use this when a change crosses a trust boundary. For an internal refactor with unchanged access and data flow, follow the existing behavior tests.

1. Trace one changed entry point to its first protected read or effect.{% if profile_has_command %} In `command`, start with `rg -n -m 3 'ExportReport' src/` using the actual symbol and source root.{% endif %}
2. Write one rule per distinct boundary, for example “A workspace editor may export that workspace’s published rows, excluding private notes.” If ownership is unclear, resolve it from policy or ask before broadening access.
3. Pick the procedure for the decision at hand.{% if profile_has_skills_read %} Use `skills_read` with `need` set to `secure-a-feature` and `resource` set to the linked path.{% endif %}
4. Apply the rule at the enforcement point within the requested scope. Separate controls needed for correctness from optional deployment hardening.
5. Report the boundary, allowed and denied outcomes, any residual effects and remaining configuration. Mark untested assumptions explicitly.

## Procedures

- [Files, paths, outbound destinations and rendering](references/validate_inputs_and_outputs.md)
- [HTTP routes, resolvers and webhooks](references/secure_an_api_endpoint.md)
- [Ownership, roles, tenants and queued jobs](references/enforce_resource_permissions.md)
- [Data handling, retention and encryption](references/protect_sensitive_data.md)
- [Errors, partial writes and retries](references/handle_security_failures.md)
- [Evidence for a changed control](references/verify_security_controls.md)
