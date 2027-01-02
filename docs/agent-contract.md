# Agent contract

What an agent may rely on from the host, and the rule the host keeps in return: both sides decide from structured facts, never from prose.

**See also:** [Agent tool feedback](agent-tool-feedback.md) · [Open Agent Rules](open-agent-rules.md) · [Authorization](authorization.md) · [Docs map](README.md)

**Machine truth:** [`schemas/guidance_registry.json`](../schemas/guidance_registry.json) (generated from every stock pack's `policy/<CODE>.yaml`) · [`posture-rules/`](../lycaon/config/packs/painted-wolf/platform/host/posture-rules) · [`ApiErrorCode.yaml`](openapi/vocab/ApiErrorCode.yaml) · [`user_text_behavior_closure_test.go`](../lycaon/test/contract/architecture/user_text_behavior_closure_test.go)

## Core rule: branch on codes, never interpret

Prose can be reworded between releases; a code cannot. Every refusal, redirect and completion the host returns carries a stable code on a structured surface, and the agent branches on that code alone:

- a reject block in a tool-role message carries a `Code:` line;
- a tool result on the wire carries ordered `feedback[]` entries (`code`, typed `details`, optional `subject`); `codes[]` is only a compact projection of them for card selection;
- a tool's own JSON envelope may carry a `hint_code`.

The registry publishes each guidance and OAR code with its `branch_instruction` (authored as `instead`). Posture denials are published by the posture rule files, and prompt-intake and attachment codes by the closed `ApiErrorCode` vocabulary ([Prompt attachments](prompt-attachments.md)). Everything else in a block is presentation. Codes are agent-public: a code's meaning is never reused for something else, and a deprecation names its successor.

A rejection is terminal for that call. The agent adapts its plan or asks the person; replaying the same mutation with the same inputs cannot succeed.

## Repetition

The loop guard counts model responses, not calls. An identical call is a repeat only while it stays consecutive among effectful calls: a successful effectful call by another tool resets the count, so rebuilding after an edit is not a repeat, while read-only surveys do not reset it.

Two rules count rejections by code, and they count different things. `DOOM_LOOP_REPEAT` with `data.code` needs consecutive rejections of a byte-identical call. A call in between that may have changed something ends the count, and so does a change from elsewhere: a person's message or approval, a finished job, a worker's result, or other contents in an attached folder. A command whose every step is recorded as without effect does not. `DOOM_LOOP_CODE_REPEAT` accumulates across every argument shape and survives a success in between, so rewording a rejected call does not reset it.

## Posture and surface

Each session posture, and a project with no attached folder, is one declarative rule file that denies at invoke. A posture's read-only boundary is not always a rule: a vet turn resolves to an observe-only coordinator surface that offers no mutating tool, so a write is refused as `COORDINATOR_TOOL_DENIED` before any posture rule runs.

The callable set is compiled per turn from the surface, the resources it implies, enabled MCP servers and activated names ([Coordination](coordination.md)). Profile and posture gates still apply at invoke. A tool absent from the schema is not called; a tool blocked at invoke returns a code.

## Human checkpoints

The person decides through one checkpoint bus; clients branch on its `kind`, never on titles. A checkpoint records consent for an invocation that has already passed its profile and policy gates.

- `tool_approval` blocks at the stage its immutable plan names. The plan holds the exact subject, the reviewed presentation and host-authored options; an option may install several typed grants at once. Asks come only from structured request fields, never from child output. What a card asks for and how grants are scoped is in [Authorization](authorization.md).
- `content_apply` blocks after the tool body is computed and before disk. It carries host-authored hunks; partial approval selects hunk ids, and the host composes the final bytes from the stored before-content. A client never submits alternate file content. Approving may also leave the named file out of later reviews, for a day or without an end; that skip belongs to the file in its project, changes no review rule, and opens no other approval.

A rejected `tool_approval` returns `approval_denied`; a rejected `content_apply` returns `CONTENT_APPLY_REJECTED`, with the person's redirect when they gave one. A checkpoint that ends without a decision (expired or canceled) is not a refusal and can be retried.

There is no checkpoint for writing into a file the person has open: the write lands in their editor document and saves as their own save would ([Files](files-live.md#the-open-document-is-the-file)).

## Role boundaries

Raw reject blocks are not passed between roles (coordinator, worker, scout); context is sanitized at each boundary. Personas state this contract in the prompts their packs ship ([Agent prompt templates](agent-prompt-template.md)): branch on `Code:`, and never satisfy a gate through chat prose.

## Host decisions use structured facts

The host keeps the same rule. Coordinator and session behavior come from machine state and explicit actions, never from classifiers over chat:

- transcript structure (intent boundaries, tool-call and result pairs);
- tool identity, structured arguments and reject codes;
- the session ledger (workers in flight, progress, pending overlays);
- confinement facts, including how a failed run's boundary attributes it;
- wire fields, manifests and catalog YAML;
- explicit human actions (approve APIs, workflow start, session flags).

A user message that discusses policy ("we do not allow compatibility steps here") must not queue a kick, set a prompt gate or dispatch work; only an explicit tool call or human action does. A workflow starts only through an explicit host action; a coordinator's row in `workflow_proposals` records a proposal and cannot authorize one.

The guard is structural rather than a list of names. A contract test walks the coordinator and session packages and fails when user text reaches a behavior sink, when error prose is parsed instead of a typed error, or when a prompt gate is not registered. Because it matches shape, a new classifier fails under any name. Tool-output compaction likewise routes on tool identity and a class stamped at commit, never on a substring of tool output.

A host marker that is read back is machine state only if it has one spelling, so each marker is defined once in `hostmarker` (generated into Den) or, while private to the guidance layer, composed from those.

One bounded exception: an adapter may read prose when an external protocol supplies no typed equivalent (provider feature negotiation, retry categories, OS credential-store messages). It translates that input at once into a typed outcome for a conservative fallback or diagnostic, and an upstream status or code takes precedence. Coordinator, workflow, permission and evidence decisions never branch on the original text.
