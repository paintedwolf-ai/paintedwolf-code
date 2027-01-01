# Visual surface

One `VisualArtifact` model carries authored mockups, captures of running surfaces, user images, fetched images, workspace images, filmstrips and timelines. Producers create artifacts; the model and Den reference them by durable identity.

**See also:** [Grounding](grounding.md#surface-verification) · [Secrets](secrets.md#images-before-perception) · [Den](den.md) · [Coordinator ask user](coordinator-ask-user.md#artifact-refs) · [Compatibility](compatibility.md)

**Machine truth:** `VisualArtifact`, `ArtifactReferenceKind` and absence reasons in [`openapi/components/schemas/session/artifacts.yaml`](openapi/components/schemas/session/artifacts.yaml) · records in [`internal/visual/records.go`](../lycaon/internal/visual/records.go) and the `artifacts` / `artifact_refs` tables in [`internal/db/schema.sql`](../lycaon/internal/db/schema.sql) · evidence kinds in [`evidence-kinds.yaml`](../lycaon/config/packs/painted-wolf/platform/guidance/evidence-kinds.yaml) · `Vision` in [`internal/llm/modelinfo/capabilities.go`](../lycaon/internal/llm/modelinfo/capabilities.go) · perception window in [`prompt-budgets.yaml`](../lycaon/config/packs/painted-wolf/platform/host/prompt-budgets.yaml) and [`providerwire/tool_perception.go`](../lycaon/internal/llm/providerwire/tool_perception.go) · screening and OCR in [`internal/visualscreen`](../lycaon/internal/visualscreen) · capture, drive, measurement and video decoding in [`internal/browser`](../lycaon/internal/browser), with tool contracts under [`platform/tools/schemas/`](../lycaon/config/packs/painted-wolf/platform/tools/schemas) · sheets in [`internal/contactsheet`](../lycaon/internal/contactsheet), timelines in [`internal/timelinearchive`](../lycaon/internal/timelinearchive)

## One artifact, several faces

A render (authored intent), a capture (observed pixels of a running page or terminal), a user attachment, a fetched image and a workspace image are the same kind of record with a different source face. The same record is perceived by a vision model, projected by Den as a thumbnail, evidence preview or review card, and cited by reports. One model means one identity, one retention rule, one screening path and one absence vocabulary, instead of a separate store and failure mode per producer.

The visual plane carries bytes and visual provenance only. Plans, findings and workflow state stay in their own planes and reference an artifact; pixels never absorb them.

## Artifact identity

An artifact has a stable id, project and root-session scope, source face, MIME type, content hash, size, provenance and its originating operation, message and tool. Pixel dimensions are a host fact decoded from the bytes on every write, never a producer claim, so Den can reserve an image's box before it decodes and a reloaded transcript lays out at its final height.

Bytes never ride SSE or transcript JSON; events carry metadata and a fetchable id. Tool output also puts the id in model-visible structured content, so compaction cannot erase the only route to an image. Evidence handles are citation tokens the evidence ledger mints when a tool result commits and stamps onto the record in the same transaction; a tool never sets one.

Hot access is scoped to the root session tree, because the coordinator must inspect what a worker produced; durable records are project-scoped so reports and later sessions resolve them. Producer identity survives, so attribution stays visible. Cross-project fetch is refused even when the caller knows an id: identity is not a capability.

## Durability and referencing

The record is a durable database fact; deletion leaves a tombstone. Content-addressed bytes are durable project content until explicit deletion, and identical bytes never merge two records, because two captures of the same pixels can mean different things. A reference row is one of a closed set of kinds, written in the same transaction as the fact that names the artifact, so retention and delete impact are the same question. Evidence and reports cite through the row that already holds an artifact rather than minting a new kind, which keeps a citation from silently becoming a retention claim. Bodies are stored compressed losslessly and verified against the original hash and length on read, so recordings keep their exact frames and timing.

## Absence is total

Every missing fetch has a typed reason: unknown id, foreign scope, unavailable bytes or deleted tombstone. Den renders the reason instead of a broken image, and a tombstone keeps provenance and references while withholding bytes. Unexpected byte loss and deliberate deletion stay distinguishable.

## Image intake

The host sniffs content, checks dimensions and decoded size, strips unsafe container features, and downscales within declared limits or rejects; it never truncates an encoded image. Byte signatures decide the kind, never a declared MIME type. User images become artifacts before prompt admission, and the model request keeps each image tied to its tool call or attachment so usage, grounding and audit agree.

## Video intake

A video is never attached to a model turn; the model sees frames as images. A video is decoded once at upload by the managed browser's own decoders into an overview sheet of timestamped frames, and a codec the browser cannot play is refused with nothing staged. The prompt sends that stored sheet plus the decoded duration, size and a hint to `view_video`, which draws frames at named times or across a range. The decoder page serves the video from memory on its own origin and can reach nothing else. Limits live in the attachment configuration and the [`view_video`](../lycaon/config/packs/painted-wolf/platform/tools/schemas/view_video.yaml) schema.

## Model vision

Vision is a declared capability; an undeclared model is non-vision even if an endpoint lists it. A non-vision model keeps the artifact and its structural text, and a user image sent to one gets a visible notice. Every tool result carrying an image states as a host fact whether pixels were attached and, if not, why, so the model never infers from silence what it saw. That decision is made once per request before any transport encodes, so a transport cannot drop an image on its own.

Tool images share one perception window per request. When it fills, the oldest batch leaves together, so the attached prefix changes once per batch and provider prompt caches survive between. An image outside the window stays reachable by id through `view_image`.

Vision supports appearance judgment. It is never a deterministic verification gate: structure, console errors and measured geometry remain the evidence floor for every model.

## Secret screening before perception

An image the host did not produce passes the visual gate ([`internal/visualscreen`](../lycaon/internal/visualscreen)) before any pixels reach a model: workspace images, video frame sheets, fetched images, and stored artifacts recorded as unperceived. The gate reads every text the image carries (SVG markup and embedded images, container metadata, and text recognized by the platform OCR engine: Apple Vision on macOS, the bundled Tesseract engine on Linux, see [Bundled OCR engine](dependencies.md#bundled-ocr-engine)), screens it with the outbound secret matcher, and raises the ordinary secret card with the model provider as destination ([Secrets](secrets.md#images-before-perception)).

Absence of evidence is not clean. An image whose text the gate cannot read in full (OCR unavailable or failed, an embedded reference it cannot read) raises the same card with a structured screening gap instead of a rule match. Recognition is probabilistic, so a pass is evidence of screening, not proof that no secret is present.

**Send redacted** removes each match from the bytes the model receives or withholds the pixels; it never claims a redaction it did not perform. In SVG the matched run is replaced in the source and the result screened again; in a raster the OCR span behind each match is masked and the image re-encoded. A match that cannot be located, or text that could not all be read, makes redaction unavailable and the image is withheld, while the redacted text still returns.

Host-produced images take a different path: `render_view` and `capture_page` mask matched text by structured geometry while producing the raster, only the exact rune spans a match covers. Pixels outside those spans stay unchanged; the surface is never replaced by a black substitute.

## What a capture proves

Each evidence kind grounds only its own claim. A render grounds authored intent; it cannot prove the running application looks or behaves that way. A page or terminal capture grounds the observed running surface together with its structural snapshot, console and network evidence. A viewed image or video grounds what that picture shows, not how anything runs. A geometry measurement grounds quantitative layout, spacing, overlap and contrast; a screenshot alone cannot. The grounding gate requires the kind that matches the claim ([Grounding](grounding.md#surface-verification)). On a non-vision model, appearance judgment needs human review of the referenced artifact.

A capture states the geometry it can be judged against. A render reports its canvas, including the frame height viewport units resolved against, separately from content height, because a full-content capture grows the captured region without changing the layout viewport. If a complete surface cannot fit at a legible scale, capture rejects rather than cropping or returning an unreadable whole.

Capture targets are a project static tree or a loopback application started for verification, never remote or LAN hosts, in an isolated browser context per page. Drive input is trusted browser input, and every step reports its observed effect, so input the page ignored is distinct from input that never arrived. A timeline records what settled captures miss (layout shifts, long tasks, watched geometry) on one clock with requests and errors, and derives its summary from events rather than pixels.

## Den projection

Den shows an artifact inside its producing tool row, in an explicit present strip, in a cited evidence section, or in a review card or lightbox the person opens. Only an explicit presentation reference makes a visual prominent; producing or perceiving one does not. A live preview always belongs to its exact producing invocation and never renders at the transcript tail without one.

Showing a visual to a person does not promote the coordinator's interpretation to fact. Review surfaces reference existing artifacts or workspace images resolved under the ordinary read floor ([Coordinator ask user](coordinator-ask-user.md#artifact-refs)), and the answer carries the human judgment explicitly.
