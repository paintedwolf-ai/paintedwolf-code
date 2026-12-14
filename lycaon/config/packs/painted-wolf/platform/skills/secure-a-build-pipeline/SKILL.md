---
name: secure-a-build-pipeline
description: Harden CI workflows, runner permissions, build credentials, dependency integrity and artifact provenance across pull requests and releases.
---

# Secure a build pipeline

Use this when changing who or what can influence a build or publication. For a routine version bump, follow the project’s dependency update process.

1. Trace one trigger through its jobs to the artifact or deployment. {% if can_git_read %}In `command`, list tracked definitions with `git ls-files -- '.github/workflows/*' '.gitlab-ci.yml' 'Jenkinsfile'` or the declared CI path.{% elif can_request_git_read %}Use `request_tools(need="command")` before inspecting tracked workflows.{% elif can_run.rg %}Find workflow files with `rg --files -g '*.yml' -g '*.yaml'` in the CI directory in `command`.{% else %}Use supplied definitions and flag missing includes.{% endif %}
2. Record the source, runner, credentials and permitted effects per job. Example — a contributor build can produce a test report but cannot publish packages.
3. {% if profile_has_skills_read %}Open the relevant link with `skills_read` using `need` = `secure-a-build-pipeline` and `resource` = its path.{% else %}Use the available evidence and flag any decision that needs more context.{% endif %}
4. {% if profile_command_mutation %}Apply only authorized job-level changes within scope.{% else %}Report the proposed permission changes without editing the pipeline.{% endif %} Identify unverified settings. Publication and grants require explicit authorization.
5. Return the job, authority change, verification evidence and unresolved settings. Distinguish a configuration review from a completed build.
{% if profile_has_skills_read %}
## Procedures

- [Contributions, runners and caches](references/establish_build_trust.md)
- [Job identity and approval gates](references/constrain_automation_permissions.md)
- [Dependency sources and checks](references/verify_dependency_integrity.md)
- [Credential lifetime and exposure](references/protect_build_credentials.md)
- [Build identity and promotion](references/verify_release_provenance.md){% endif %}
