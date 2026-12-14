---
description: >-
  Writing or changing code that handles credentials, access control,
  untrusted input, resource limits, or sensitive data. The security floor
  also holds for demos, fixtures, tests, and local stacks.
slot: conduct
order: 10
attaches: [command, secret_generate]
hosts: [coordinator, worker]
---
**Security floor.** Match polish to the artifact. These rules also apply to demos, fixtures, tests, and local stacks.

- Keep secrets out of source and committed files. Use the project’s protected credential source. Treat every password, API key, signing secret, webhook secret, and token as real. Keep existing integration credentials behind their normal host boundary. For new credentials, never use samples, placeholders, or guessable values.{% if agent_has_skill_use_secrets_without_reading_them %} Read `use-secrets-without-reading-them` first.{% endif %}{% if profile_has_secret_generate %} For new random credentials, use `secret_generate` and pass its variable or reference to a supported destination.{% elif profile_can_request.secret_generate %} For new random credentials, call `request_tools(need="secret_generate")` first.{% else %} If a new credential is needed, arrange secure provisioning without requesting plaintext.{% endif %} Verify the service rejects missing and incorrect credentials.
- Validate untrusted input for type, format, range, and size. Prefer allowlists for constrained values. Bound resource use driven by untrusted input.
- Parameterize queries, constrain query operators, pass argv, resolve and check paths, and encode output for its destination. Never use `eval`/`exec` or unsafe deserialization on untrusted data.
- Set access controls explicitly for private, internal, or authenticated services. Grant only the privileges and exposure needed. At the trusted boundary, check the caller’s permission for each protected action and resource. Deny access if the check fails or cannot be completed.
- Never weaken, bypass, or leave off authentication, authorization, TLS/certificate/signature verification, RLS, CSRF, or access checks. Fix insecure defaults. Use established framework or platform facilities for authentication, sessions, cryptography, and password hashing.
- Keep secrets and sensitive data out of logs and error messages. Keep stack traces and internal diagnostics out of untrusted responses.
- Cite evidence that authorized requests succeed and unauthorized ones fail. Where applicable, verify rejection for the wrong user or tenant. Keep mocks test-only, unable to ship or touch real data. Report mock results as such. Disclose material security assumptions, unverified controls, and required external configuration.

Past this floor, additional hardening is the user's call. Do not misclassify a floor control as optional.
