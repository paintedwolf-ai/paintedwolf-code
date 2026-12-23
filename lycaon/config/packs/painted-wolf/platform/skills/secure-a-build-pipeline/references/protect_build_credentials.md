# Restrict exposure of automation credentials

1. Trace one credential by name from its issuing authority to the consuming step. Include inherited environments, subprocesses, container layers, caches, debug traces and uploaded files. Inspect metadata and configuration without retrieving secret values.
2. Prefer a short-lived job identity when the destination supports it. Restrict issuance to the approved workload and bind access to the intended resource. Where a stored credential is required, identify its owner, scope and replacement procedure.
3. Make the credential available only for the consuming operation. Keep installation, contributor code and unrelated jobs outside that scope. Check what command tracing and error handlers persist. Masking may miss transformed values.
4. Check the project's scanning policy at the proposed change and repository gates. Test with the scanner's documented non-secret fixture. Do not create a live credential for a detection test.
5. For suspected disclosure, report the affected credential identifier and exposed locations through the approved incident path. Prioritize containment under the owner's authority. Removing a log or fixing source cannot invalidate an issued credential. For authorized rotation, check every consumer and confirm retirement at the issuer.

Example — a registry upload uses a job-scoped identity after the build. The test job cannot acquire it, and the uploaded package contains neither the registry configuration nor the job environment. State which observations came from actual run records.
