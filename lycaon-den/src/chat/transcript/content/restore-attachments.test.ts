import { describe, expect, it } from "vitest";
import { wireProject } from "../../../api/mocks/project-fixture.ts";
import type { MessageContentPart } from "../../../api/types.ts";
import { attachmentChipLabel } from "../../composer/composer-attachments.ts";
import { retainedComposerAttachment } from "../../composer/composer-attachment-persistence.ts";
import { promptPartsFromPendingAttachments } from "../../composer/prompt-parts.ts";
import { restorePendingAttachments } from "./restore-attachments.ts";
import { projectUserMessageParts, transcriptChipTarget } from "./user-message-parts.ts";

describe("restoring a recorded request", () => {
  const project = wireProject("/repo");
  const projectId = project.id;
  const rootId = project.roots[0]!.id;
  const retrieval = { content: "selection", origin: "retrieval", authority: "none", trust_tier: "untrusted" } as const;

  it("opens and re-sends distinct file and folder siblings after draft storage", () => {
    const parts: MessageContentPart[] = [
      { ...retrieval, reference_kind: "path_file", root_id: rootId, path: "./@repo/a\\b ", start_line: 2, end_line: 4 },
      { ...retrieval, reference_kind: "path_file", root_id: rootId, path: "./@repo/a\\b" },
      { ...retrieval, reference_kind: "path_folder", root_id: rootId, path: " folder " },
      { ...retrieval, reference_kind: "external_file", path: "/outside/file " },
      { ...retrieval, reference_kind: "external_folder", path: "/outside/folder " },
    ];
    const { chips } = projectUserMessageParts("", parts);
    expect(chips[1]?.label).toBe("a\\b");
    expect(chips.slice(0, 3).map((chip) => transcriptChipTarget(chip)?.path)).toEqual(parts.slice(0, 3).map((part) => part.path));
    const restored = restorePendingAttachments({ projectId, sessionId: "chat", project, contentParts: parts });
    expect(restored.droppedCount).toBe(0);
    const drafts = restored.pending.map((item) => retainedComposerAttachment(item, projectId)!);
    expect(drafts.map(attachmentChipLabel)).toEqual(chips.map((chip) => chip.label));
    expect(drafts[0]?.name).toBe("a\\b ");
    expect(promptPartsFromPendingAttachments(drafts).references).toEqual([
      { kind: "path-file", project_id: projectId, root_id: rootId, path: parts[0]!.path, start_line: 2, end_line: 4 },
      { kind: "path-file", project_id: projectId, root_id: rootId, path: parts[1]!.path },
      { kind: "path-folder", project_id: projectId, root_id: rootId, path: parts[2]!.path },
      { kind: "external-file", project_id: projectId, path: parts[3]!.path },
      { kind: "external-folder", project_id: projectId, path: parts[4]!.path },
    ]);
  });

  it("preserves payload names while dropping blank paths and detached roots", () => {
    const restored = restorePendingAttachments({ projectId, sessionId: "chat", project, contentParts: [
      { ...retrieval, origin: "attachment", attachment_kind: "text", source: " name ", media_type: "text/plain", blob_id: "blob", size_bytes: 12 },
      { ...retrieval, reference_kind: "path_file", root_id: rootId, path: "   " },
      { ...retrieval, reference_kind: "path_folder", root_id: "detached", path: " folder " },
    ] });
    expect(restored.droppedCount).toBe(2);
    expect(restored.pending).toMatchObject([{ kind: "text", name: " name ", blobId: "blob" }]);
  });
});
