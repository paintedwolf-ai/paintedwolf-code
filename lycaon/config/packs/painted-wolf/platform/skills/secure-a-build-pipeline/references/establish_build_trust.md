# Trace trust through the build graph

1. Start from the relevant event. Record who can supply the event payload, workflow definition, checked-out revision and build scripts. Follow reusable workflows and local actions that can execute in the job. Treat generated files and dependency lifecycle scripts as inputs too.
2. Mark each transition to a runner with more access. Separate contributor-controlled execution from jobs with publishing rights, persistent private state or internal network access. Keep event text out of generated shell source. Use structured inputs with appropriate validation.
3. Check what survives a run. Keep writable caches separated by trust level, use clean workspaces and verify inputs before a privileged job consumes them. An artifact from an untrusted build remains untrusted after a manual approval.
4. Follow the actual merge or release rule to the checks it requires. Match checks to the risks in scope, such as dependency policy, source analysis or credential scanning. Identify skipped paths, missing results and advisory-only checks. Verify treatment of changes to the workflow itself.
5. Use the CI provider's validator or an isolated fixture to compare a contributor event and a protected revision. Record which jobs may run and where each result is used. Do not publish during verification.

Example — a pull request uploads a coverage report. A privileged reporting job consumes a bounded data format from that run. The release job builds independently from reviewed source and never executes the contributor artifact.
