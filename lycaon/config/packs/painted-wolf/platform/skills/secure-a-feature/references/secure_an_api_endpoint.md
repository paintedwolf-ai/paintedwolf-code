# Secure a route or resolver

1. Inspect the route registration, middleware order and one representative handler. Identify any alternate route or resolver that reaches the same operation. Record which layer authenticates the caller and which layer authorizes the requested action on that record.
2. Define separate input and response shapes. Accept only client-writable fields. Derive identity, ownership and privileges from trusted state. Use the framework serializer and the declared media type. Check nested responses and error objects for fields beyond the caller's view.
3. Bound request work where it multiplies. For lists, cap page size. For graph queries, account for fan-out, batching and nested field access. For costly operations, use the project's existing quota policy when exposure warrants one.
4. Match browser protections to credential transport. For ambient browser credentials, preserve request forgery protections on state changes. Check actual origin policy, transport and cookie handling at the deployed boundary. Origin restrictions alone cannot establish caller permission.
5. For a webhook, use the provider's verifier on the exact signed representation before acting. Enforce its freshness contract and make retries safe using a durable delivery identity. Keep verification failure distinct from a legitimate repeat delivery.

Example — an invoice update accepts a memo. The invoice owner and account balance come from the service. Test a valid edit, a request containing a server-owned field and a different account's invoice. Verify the persisted record and returned fields in each case. If a gateway supplies identity, report which gateway behavior was verified.
