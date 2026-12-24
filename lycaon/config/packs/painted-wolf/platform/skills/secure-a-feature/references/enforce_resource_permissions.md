# Enforce permissions on the resource

1. Write the decision as actor, operation, object, scope and required relationship. Determine who can change that relationship. Use the project's policy service or data access layer as the authority.
2. Check the full path for the affected operation. Scope lookups, counts and lists before pagination. For nested resources, establish both parent membership and the child's actual parent. Never take a tenant ID from the request as proof of membership.
3. Keep decisions valid through the effect. For mutable ownership, use a scoped write or transaction that checks current authority at the write. Treat a missing policy answer as denial. Preserve the service's rules for concealing resource existence.
4. For deferred work, record who requested the operation, what was authorized and when authority must be evaluated again. A service identity's broad storage access does not convey the requester's permissions. If durable delegation is intentional, enforce its scope, expiry and revocation rules.
5. Compare the same operation across principals. Inspect the result, persisted state and downstream activity. If the policy for revoked access is unclear, resolve it before changing semantics.

Example — an export starts while an editor belongs to a workspace. Membership ends before download. If access depends on current membership, the old job ID must no longer yield the file. Check both the application download path and any delegated storage link covered by that policy.
