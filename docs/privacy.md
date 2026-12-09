# Privacy and your data

The design rules that keep a person's data on their machine. The user-facing account of what leaves the machine, what stays and how to remove it is the website manual's Security and privacy page.

## No telemetry

The app has no analytics, crash reporting, usage beacons or third-party error SDKs. Diagnostics are built on the device and leave it only when the person shares them.

Nothing about turns, decision receipts or project content is uploaded for training. Painted Wolf keeps no server copy of anyone's data.

## Every outbound request has a registered purpose

The app's own network clients are bound, at construction, to a purpose in the closed inventory in [`internal/egressclass`](../lycaon/internal/egressclass/egressclass.go). Each purpose declares who chooses the destination, the transport, any fixed endpoints, whether a person starts it and how a failure is reported. The engine's HTTP clients take a purpose when they are built, and the update check, extension-pack Git fetches and advisory downloads have entries of their own. No outbound surface exists without a reviewed entry, so the inventory is the list to audit.

The largest flow is the configured AI provider, which receives prompts and code context under that provider's terms. Web research fans out to the providers in [`web-research-providers.yaml`](../lycaon/config/packs/painted-wolf/web-research/host/web-research-providers.yaml); that catalog owns which are bundled and which are on by default.

Programs the agent runs are not app clients. Their network access is governed by the sandbox, the host broker and approvals ([Security § Egress](security.md#egress)).

## Backups carry content unredacted

Credentials live in the encrypted vault and are excluded from backups and diagnostics ([Secrets](secrets.md)). Conversation and retained project content is kept without redaction, so a backup holds any secret the person pasted into that content.

## The local decision model

Bialy, the decision engine, runs a frozen Laya backbone with three trained heads on the device. Every installer ships the engine, the checkpoint and the heads, so nothing is downloaded for them and decisions make no network request. Its receipts stay in the local store with the rest of the history, and no training data leaves the machine ([Decision engine](decision-engine.md)).

Local models download only when the person chooses a size, from Painted Wolf's download host. They are signed, and the app checks the pinned digest and then the signature before loading.

## See also

- [Security](security.md): what the agent can reach and what bounds it
- [Secrets and redaction](secrets.md): the credential vault, outbound screening and reveal
- [Compatibility](compatibility.md): what survives an upgrade
