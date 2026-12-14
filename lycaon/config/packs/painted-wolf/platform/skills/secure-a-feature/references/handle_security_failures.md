# Define the outcome of a failed control

1. List the changed operation's decision point, first durable write and first external effect. Identify which failures happen before permission is established. Stop protected work on those paths, including when a policy dependency is unavailable.
2. Separate known rejection, known completion and unknown outcome. Roll back related local writes where the store supports it. For remote effects with an uncertain result, reconcile by operation identity before retrying. Avoid claiming a remote effect was reversed without evidence.
3. Map expected errors to the service's public error contract. Give the caller enough information to recover without disclosing another party's records, private paths or internals. Keep a correlation ID and a bounded reason code for operators. Exclude credentials, raw bodies and sensitive field values from telemetry.
4. In an isolated test, simulate the dependency failure at the affected boundary. Check the returned error, durable state, queued work and diagnostic event. If only a stub was exercised, identify the integration still unverified.

Example — an export request cannot establish workspace membership. No job or link is created. A timeout after enqueue has a different outcome: look up the existing operation before permitting another job. Report the observed effect in both cases.
