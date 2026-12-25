# Derive permissions from job effects

1. Inventory each job on the changed route. For every external effect record the service, resource, operation, caller identity and reason. Include inherited permissions from reusable workflows and the runner environment.
2. Start from the smallest usable default. Grant writes to the individual job and destination that need them. Separate validation from publication and production promotion. Check whether the platform combines or replaces defaults at each level.
3. Inspect who may change the workflow, protected ref, approval rule and target environment. Confirm that the approval binds the reviewed revision and intended destination. If policy lives outside version control, obtain read-only evidence or record the setting as unknown.
4. For delegated cloud access, check provider trust conditions against the issuer, audience and workload identity. Restrict accepted repositories, environments and revisions according to the provider's supported claims. Limit the resulting role separately.
5. Compare permitted effects for the expected event and an ineligible event using policy simulation or existing run metadata. If only configuration is available, show the computed policy and identify what requires a hosted check.

Example — a documentation preview reads source and uploads an ephemeral preview. Only the approved publication job can update the production site. A new contributor workflow must not inherit the production identity.
