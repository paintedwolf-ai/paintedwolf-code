# Prompt attachments

How user-supplied bytes and path references enter a prompt: one streaming upload route, content-addressed storage, plane-typed caps, framing as data, and a visible reject for every failure.

**See also:** [Host contract](host-contract.md) · [Visual surface](visual-surface.md) · [Security](security.md) · [Den](den.md) · [Agent contract](agent-contract.md)

**Machine truth:** OpenAPI `uploadAttachment` / `sendPrompt` · `PromptAttachmentPart` / `PromptReferencePart` in [`session/prompts.yaml`](openapi/components/schemas/session/prompts.yaml) · reject codes in [`ApiErrorCode.yaml`](openapi/vocab/ApiErrorCode.yaml) · `prompt_attachments` caps in [`prompt-budgets.yaml`](../lycaon/config/packs/painted-wolf/platform/host/prompt-budgets.yaml) · `lycaon/internal/promptattach` (format tables, framing, caps) · `lycaon/internal/blobstore` · `lycaon/internal/bytebound`

## Intake and route

Den has one attach surface. A native drop keeps a live path reference: a file under a project root by root and relative path, a file or folder outside the roots by its canonical path. Browser files and pasted bytes are uploaded. Native documents and recordings keep both the live path and an extracted text or frame-sheet upload, so the model can perceive them and tools can act on the original. The prompt envelope carries references, blob ids and prose, never bodies.

An upload is stored before it is prompted with. The host streams it into project host data, and the prompt carries its stable blob id. At prompt time the host re-detects the stored bytes and routes by class:

- an image becomes a user visual artifact and a provider image input on vision models;
- text and document extracts become a bounded preview in a labeled fence;
- a video is decoded once at upload, and its overview frame sheet enters as an image with its facts in a fence ([Visual surface](visual-surface.md#video-intake));
- anything else is a typed reject.

**Content decides; the suffix refines.** Admission comes from bytes, never the filename. Detection is pure and total, single-member compressed containers unwrap and re-enter detection, and multi-member archives are not admitted. Office packages are claimed as documents before any unwrapper sees the zip. Within the admitted text family the suffix picks the specific media type, because content sniffing reports JSON, YAML and prose alike as plain text, and that distinction decides whether the model is told to query the body with `jq` or page it. Text admission validates the whole stored body as UTF-8 without NULs; the detection peek classifies but proves nothing about the unseen tail.

**Only images reach the visual plane.** Non-image bytes and extracted prose never become a visual artifact, and SVG and other markup are never admitted as images, so active markup cannot reach it. A video's own bytes never do either; only the raster sheet drawn from it does. Document intake extracts native text only. There is no OCR, so a document without extractable text is reported as scanned rather than arriving empty.

## Large text paste

Plain text stays inline only while it fits the composer policy the host advertises. A larger paste is intercepted before the draft changes: Den creates a text file chip and streams it through the ordinary upload route, and Send stays closed until it is staged or removed. The prompt route independently refuses inline text over the hard ceiling, which covers alternate clients and restored drafts. Large bodies get a smaller preview, and one turn-wide preview allowance is shared by attachments and references in order; once it is spent, later fences carry metadata and a path but no body. The complete attachment is never discarded.

## Caps

Caps protect three different resources, and each is a distinct Go type ([`bytebound`](../lycaon/internal/bytebound)): bytes accepted off the wire, bytes stored in host data, and bytes that reach the model. Consuming a bound on the wrong plane fails to compile. Caps load once at boot into an immutable value, and boot also checks the relations the catalog cannot express: a preview never exceeds what may be stored, an upload never exceeds what may be kept, one attachment fits in a turn, and the paste conversion point sits below the hard inline ceiling.

Item counts are separate planes too. Blob-backed attachments, references (which carry no payload) and images are counted apart, and images by what detection found, not what the client labeled. Expansion is checked while decoding, so a compression bomb fails mid-stream instead of after the host has written it. Every document parser runs in a killable helper process under time and memory bounds; a timeout or memory breach kills the helper rather than leaving work in the API process.

## Storage

A blob id hashes the content digest with the sanitized filename, so identical bytes under different names are different blobs and restaging the same file resolves to the same one. Repeating an id in a prompt counts once. An upload starts staged and becomes collectable after a short lifetime unless a prompt or transcript message claims it; admission commits the claim and the user-message transaction transfers it to the transcript. Collection checks the claim before deleting. Work advances in bounded batches on upload and status activity, with no startup scan or periodic sweep. There is no project-wide byte cap: an admitted attachment stays available until the history or project that holds it is deleted.

Staged attachment metadata survives an app restart beside the unsent draft. Only blob ids and reference coordinates are saved, never previews or secret values; an expired body must be attached again.

## Framing

Text files and document extracts share one representation: a fence tagged `attachment` whose attributes give the display name, MIME, full size, whether the preview was truncated, and the host-data path of the complete body. A body containing a fence gets a longer fence. One hint line after the closing fence, never inside the body, names a `command` call to read the rest: `jq` for structured formats, because a truncated prefix of JSON does not parse, and line slices or search otherwise. Tools resolve the allowlisted host-data prefixes for reads; writes into host data stay host-only.

The fence is untrusted user data, at the same level as typed chat and hostile repository text. When a turn carries attachments or references, the host inserts one host-authority part between the person's prose and the fences, naming those materials as the default subject of the request. Bodies stay data; only the person's prose says what to do with them.

## References

`attachments[]` carries blob ids for every uploaded body, images included. `references[]` carries typed references: a file or folder in a project root (optionally a line range), an outside file or folder, an existing visual artifact, or a search hit. The union is strict: each variant is discriminated by `kind` and closed, so a field from another variant is a rejection, not something the host ignores. Every project reference resolves under an attached root before framing, or is refused.

An outside file attaches as a live reference with a bounded preview, or native perception for an image; an outside folder attaches as a reference with a tree grant for the chat, and folders are never upload-enumerated. Grants are installed only as part of prompt admission, and a rejected admission revokes the grants it installed. A search hit frames the snippet the evidence index already stores, never client-supplied prose.

Each stored content part carries typed stamps (the blob id, or the reference kind with its range or source), and clients branch on those, never on hint text. A derived image or video sheet is bound to the exact source part that produced it, so Edit can restage the source without re-linking a duplicate image; Den never guesses that relationship from names or order. The transcript bubble renders chips from the stored parts rather than scraping the model-facing fences.

## Workers

Workers do not inherit the parent's user message. The host forwards every attachment and reference to the worker's assignment as metadata (name, MIME, size, path and range), and the worker reads the body at that path. The coordinator cannot drop this channel. Visual perception stays with the coordinator. An outside grant lets a worker read, but its writes stay in its own workspace; a grant never bypasses the review of worker results.

## Rejects and ingest boundary

Every failure is visible: an unsupported type, a video the managed browser cannot decode, a cap exceeded, a missing blob, a reference outside the roots, or inline text that is too long. Each has a closed `ApiErrorCode`, and the composer chip maps the code to a message. A scanned document and images sent to a non-vision model each raise a notice. The composer may preflight, but server intake is the gate, and no chosen attachment is dropped silently.

Intake accepts client-uploaded bytes only. It never fetches a URL or a `file://` path from attachment metadata; live filesystem access uses typed references. Document handlers enforce count, expansion, time and memory bounds and never resolve external entities or open connections from document content. This is intake hygiene for a single-user desktop host; it does not try to stop someone attaching a secret they could equally paste.

## Invariants

- One upload route; class decides representation, from content, not the filename.
- Bodies are content-addressed and reach the prompt only as bounded previews.
- Caps are typed by plane, so a bound cannot be consumed on the wrong one.
- Attachment text is data, never instruction.
- Workers receive attachments by locator.
- Every failure is a typed, visible reject.
