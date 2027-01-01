# Coordinator ask user

A row of `user_questions` is the coordinator's host-mediated channel for a decision that must interrupt the current turn. It parks the coordinator, renders a bounded form in Den, and gives the person's answer to the model as a message of its own.

**See also:** [Coordination](coordination.md) · [Workflows](workflows.md) · [Session](session.md) · [Authorization](authorization.md) · [Secrets and redaction](secrets.md#protected-user-responses) · [Den](den.md)

**Machine truth:** relation `user_questions` in [`record-relations.yaml`](../lycaon/config/packs/painted-wolf/platform/tools/record-relations.yaml) · admission, modes, rejection codes and workspace image refs in [`lycaon/internal/workflow/inputs/`](../lycaon/internal/workflow/inputs) · answer endpoints in [`paths/workflows.yaml`](openapi/paths/workflows.yaml)

## Why the question is a record

A plain assistant question has no machine identity, validation or durable relation to the workflow state it blocks. A host-mediated ask has a stable identity, typed choices or bounded text, optional visual evidence, an explicit parked and running transition, one answer channel, and replay across reconnects. It is for information the coordinator cannot safely infer or find by in-scope investigation, not a way to narrate progress.

## Lifecycle

```mermaid
stateDiagram-v2
    [*] --> Running
    Running --> Parked: question row committed
    Parked --> Parked: reconnect / replay
    Parked --> Running: valid answer committed
    Parked --> Canceled: run canceled or superseded
    Running --> [*]
```

Admission persists the request before the turn counts as parked. Each ask has one host-assigned identity, the key for admission, replay and answer routing. An answer is accepted only for that request while its run is active, with the revision the person reviewed; the durable answer is committed before the coordinator wakes. The call's result says that the row was written and stays that way, because a request may already have carried it. A reconnect projects the existing request and never creates another, and only one ask may be pending at a time. A canceled or superseded request is terminal and is never rebased onto a newer workflow revision.

After a successful ask the coordinator's turn stops. It cannot issue more tools or give a final answer that implies the question was answered. The host enforces this from the committed row, not from the assistant's prose.

### A question inside a program

The row parks the turn of the call that wrote it, so what the same command does around it is settled by three rules, shared by every row that ends or parks a turn:

- The row is the only change of its commit. Changes beside it are refused with it.
- Nothing of the command starts after it. Later shell statements do not run and later database requests are refused; the result names them. Ordinary file writes of a Python program that is already running stay ordinary effects.
- A second such row in the same call withdraws the first, so the person never sees a question that the command itself contradicted.

## One decision, three modes

An ask holds one concise decision: a prompt, a response type (text, single choice, multiple choice or secret), a few options and up to a few artifacts. Several decisions are several asks. The coordinator describes the decision; Den chooses the presentation.

Artifacts select the mode. With none, the ask clarifies and the coordinator supplies any choices. With artifacts, it asks for review, and the host composes the choices (approve, request changes, reject) or takes free text. Comparing artifacts is never inferred; it is requested explicitly, and the host labels one choice per artifact. Review and compare answers are host-composed because the answer vocabulary must be predictable, so coordinator-supplied choices there are rejected.

A question shares presentation with workflow checkpoints, not state. Authorization decisions enter the authorization ledger, checkpoint answers enter workflow human state, and an ask's answer returns to the coordinator that asked.

## Artifact refs

A ref is either an artifact id or evidence handle in the current session tree, or a workspace image path. A handle resolves to the newest artifact carrying it, and the artifact must be present and previewable. A path is read under the same read floor as any other read (attached roots, read scope, control-plane deny, no symlink escape), must be an image within the size cap, and must decode as the type its extension names. Video is not accepted from the workspace.

A workspace image is copied into the store as an artifact marked not perceived: a person sees it on the card, and a model that views it later is screened first. The copy is made only after the ask passes its other checks, so a refused ask stores nothing. Any failing ref rejects the whole ask with a code naming the problem, rather than rendering a partial form. The request keeps its artifacts available until it ends. A ref never pins authority or proves the coordinator's reading of the image.

## Who may ask

Workers cannot ask. A worker reports a blocked dependency to the coordinator with the exact missing decision, and the coordinator resolves it from existing authority, reassigns the work or asks the person. That keeps one human interruption queue.

A run executing under an inherited Blueprint approval may not ask at all, and that refusal precedes every other check. The person approved the exact bytes governing the work; reopening a decision mid-run would let it negotiate around content that was approved as a whole. A child that finds the plan insufficient reports upward.

## Answer channel

The host gives a text or choice answer to the model in a message of its own with the identity and purpose of the request; it is not a message the person typed. Den may make submission feel like a reply, but it submits the request's identity instead of asking the host to infer that later prose is an answer. That makes retries idempotent and leaves everything the model has read as it was sent. A question that a rewind removed takes its answer with it. An answer to a question that a workflow asks takes the same way and names the question, because the model did not ask it. The message carries option ids or text and the answer time; the coordinator branches on ids and treats free text as user-authority content.

### Protected secret responses

A secret answer never becomes ordinary feedback. Den sends the raw value to a dedicated write-only endpoint for the exact pending ask and reviewed revision; the general feedback endpoint refuses it. The host stores the bytes in the encrypted vault and records only value-free origin, scope and lifecycle metadata. The coordinator wakes with the managed secret reference, and the transcript says a protected value was supplied without showing it. Workflow variables, messages, events and tool results never receive the value ([Secrets and redaction](secrets.md)).

## Invariants

- One admitted ask creates one durable request and one deterministic transcript projection.
- The coordinator parks immediately after admission.
- Text and choice answers reach the model in a message of their own, whole and once; a secret answer brings only its managed reference.
- Raw secret values never enter feedback, workflow variables, events, transcripts or tool results.
- Workers relay human dependencies through the coordinator, and an inherited Blueprint approval forbids the ask.
- Artifacts select review, compare is explicit, and review and compare choices are host-composed.
- Artifact refs are verified ids, evidence handles or workspace paths read under the read floor.
- Workflow and authorization lifecycles stay distinct despite shared presentation.
- Structured ids carry decisions; display prose explains them.
