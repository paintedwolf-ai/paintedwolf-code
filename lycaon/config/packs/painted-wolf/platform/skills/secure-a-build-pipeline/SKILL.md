---
name: secure-a-build-pipeline
description: Harden CI workflows, runner permissions, build credentials, dependency integrity and artifact provenance across pull requests and releases.
---

# Secure a build pipeline

Use this when changing who or what can influence a build or publication. For a routine version bump, use `upgrade-dependencies`.

1. Trace one trigger through its jobs to the artifact or deployment.{% if profile_has_command %} In `command`, use `git ls-files -- '.github/workflows/*' '.gitlab-ci.yml' 'Jenkinsfile'` or the project's declared CI path. Follow only includes on this route.{% endif %}
2. Record the source, runner, credentials and permitted effects per job. Example — a contributor build can produce a test report but cannot publish packages.
3. Choose the relevant boundary below.{% if profile_has_skills_read %} Open its path with `skills_read` using `need` = `secure-a-build-pipeline` and `resource` = the linked path.{% endif %}
4. Compare the proposed policy with the effective permissions. If external settings are unavailable, identify the dependency. Keep publication, grants and repository administration within explicit authorization.
5. Return the job, authority change, verification evidence and unresolved settings. Distinguish a configuration review from a completed build.

## Procedures

- [Contributions, runners and caches](references/establish_build_trust.md)
- [Job identity and approval gates](references/constrain_automation_permissions.md)
- [Dependency sources and checks](references/verify_dependency_integrity.md)
- [Credential lifetime and exposure](references/protect_build_credentials.md)
- [Build identity and promotion](references/verify_release_provenance.md)
