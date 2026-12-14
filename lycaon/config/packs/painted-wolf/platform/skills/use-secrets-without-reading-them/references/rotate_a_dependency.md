# Coordinate a credential change across consumers

1. Confirm authority for the affected environment and identify the issuer, consumer identities and existing rotation mechanism. Work from named references and deployment metadata. A host reference and the credential issued by a remote service have separate lifetimes.
2. Determine whether the issuer permits overlap and whether consumers reload automatically. For routine rotation with overlap, stage the authorized replacement through the existing protected channel. For a single active credential, agree on a coordinated cutover and recovery path before invalidating access.
3. For suspected exposure, follow the incident owner's containment decision. Do not keep a compromised value active for convenience or restore it as a fallback. If authority ends at application configuration, report the issuer-side action still needed.
4. Verify each consumer through an ordinary, low-impact operation. Include scheduled workers and long-lived clients if they cache credentials. Keep only status, reference name, environment and time in the evidence. If a consumer fails, pause the rollout and use the approved recovery path.
5. After authorized retirement, verify issuer-side revocation independently from host cleanup. Use issuer metadata or an approved isolated check. Remove temporary references and document any surviving client sessions. Never extract a retired value to prove it stopped working.

Example — a web process and a nightly worker share a service identity. A successful web request confirms only the first consumer. Check the worker's next authorized operation or its isolated equivalent before reporting completion. If the worker cannot run in the available environment, report that gap.
