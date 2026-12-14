# Follow sensitive data through its lifetime

1. For each changed field, identify its purpose, sensitivity under the project's policy, intended readers, copies and disposal rule. Include traces, caches, analytics, exports and backups that actually receive the field. Omit data the feature does not need.
2. Separate verification from recovery. Delegate passwords to the identity system or its password hashing facility. Keep service credentials in the established secret store. {% if profile_has_skills_read %}For credential handling, look up `use-secrets-without-reading-them` with `skills_read`.{% else %}Use only managed references when handling credentials.{% endif %}
3. For recoverable data, identify the party or storage boundary it must be protected from. Verify transport protection across each relevant hop and determine whether existing storage encryption covers the exposure. For application encryption use the established authenticated encryption facility and its nonce management. Bind scope to the record where the design requires it.
4. Record key ownership, authorized readers, version selection, rotation and recovery. Keep keys separate from protected records. If migrating, demonstrate that the previous version remains readable until migration completes. Require integrity failure to stop processing.
5. Trace deletion through derived copies. State any retention window or restore process that can reintroduce data. Leave legal classification and retention decisions with their owner if project policy is silent.

Example — a delivery address is visible to fulfillment while an order is active. Customer support sees only the region. Check both projections, the export, and a sample diagnostic event using synthetic records. Verify what remains after the retention job runs.
