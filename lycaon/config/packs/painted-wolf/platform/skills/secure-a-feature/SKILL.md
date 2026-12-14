---
name: secure-a-feature
description: Enforce API permissions, tenant isolation, input limits and sensitive field handling when changing an endpoint, import, export or background job.
---

# Secure a feature

Use this when a change crosses a trust boundary. For an internal refactor with unchanged access and data flow, follow the existing behavior tests.

1. Trace one changed entry point to its first protected read or effect. {% if can_run.rg %}In `command`, search with `rg -n -m 3 'ExportReport' src/` using the actual symbol and source root.{% elif profile_can_request.command %}Use `request_tools(need="command")` for source inspection, then follow the offered programs.{% else %}Work from the supplied handler and policy. Identify any missing caller.{% endif %}
2. Write one rule per distinct boundary, for example “A workspace editor may export that workspace’s published rows, excluding private notes.” If ownership is unclear, resolve it from policy or ask before broadening access.
3. {% if profile_has_skills_read %}Open the relevant link with `skills_read` using `need` = `secure-a-feature` and `resource` = its path.{% else %}Use the available evidence and flag any decision that needs more context.{% endif %}
4. {% if profile_command_mutation %}For authorized edits, enforce the rule at the point of use.{% else %}Identify the enforcement point and proposed change.{% endif %} Leave optional hardening to the user.
5. Report the boundary, allowed and denied outcomes, any residual effects and remaining configuration. Mark untested assumptions explicitly.
{% if profile_has_skills_read %}
## Procedures

- [Files, paths, outbound destinations and rendering](references/validate_inputs_and_outputs.md)
- [HTTP routes, resolvers and webhooks](references/secure_an_api_endpoint.md)
- [Ownership, roles, tenants and queued jobs](references/enforce_resource_permissions.md)
- [Data handling, retention and encryption](references/protect_sensitive_data.md)
- [Errors, partial writes and retries](references/handle_security_failures.md)
- [Evidence for a changed control](references/verify_security_controls.md){% endif %}
