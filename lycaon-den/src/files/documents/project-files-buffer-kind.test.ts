import { readFileSync } from "node:fs";
import { parse } from "yaml";
import { describe, expect, it } from "vitest";
import type { ProjectSourceReadResponse } from "../../api/types.ts";
import {
  bufferKindFromSourceRead,
  encodingChipLabel,
  infoCardExplanation,
  infoCardVariant,
  isLockedImageMime,
  isWorkerFileBuffer,
  FILE_BUFFER_KINDS,
} from "./project-files-buffer-kind.ts";

function res(
  partial: Partial<ProjectSourceReadResponse>,
): ProjectSourceReadResponse {
  return {
    file_id: "file-x",
    version_id: "version-x",
    path: "x",
    content: "",
    over_limit: false,
    writable: true,
    binary: false,
    size_bytes: 0,
    ...partial,
    workspace_id: partial.workspace_id ?? "workspace-1",
    workspace_kind: partial.workspace_kind ?? "project",
  };
}

describe("bufferKindFromSourceRead", () => {
  it("classifies editable text under the 4 MiB ceiling", () => {
    expect(
      bufferKindFromSourceRead(
        res({ content: "hello", sha256: "abc", size_bytes: 4 * 1024 * 1024 - 1 }),
      ),
    ).toBe("text");
  });

  it("classifies an empty editable file as text", () => {
    expect(bufferKindFromSourceRead(res({ content: "", sha256: "empty" }))).toBe("text");
  });

  it("classifies over-limit metadata as info", () => {
    expect(
      bufferKindFromSourceRead(
        res({
          over_limit: true,
          size_bytes: 4 * 1024 * 1024 + 1,
          mime: "text/plain",
          modified_at: "2026-01-01T00:00:00Z",
        }),
      ),
    ).toBe("info");
  });

  it("classifies sniffed PNG as image", () => {
    expect(
      bufferKindFromSourceRead(
        res({ binary: true, mime: "image/png", size_bytes: 1200 }),
      ),
    ).toBe("image");
  });

  it("classifies ELF binary as info", () => {
    expect(
      bufferKindFromSourceRead(
        res({ binary: true, mime: "application/x-executable", size_bytes: 900 }),
      ),
    ).toBe("info");
  });

  it("requires both a binary source and a declared raw image response", () => {
    const path = new URL("../../../../docs/openapi/paths/projects/source-content.yaml", import.meta.url);
    const spec = parse(readFileSync(path, "utf8")) as {
      paths: Record<string, { get: { responses: { 200: { content: Record<string, unknown> } } } }>;
    };
    const media = Object.keys(spec.paths["/v1/projects/{id}/source/raw"]!.get.responses[200].content);
    expect(media.length).toBeGreaterThan(0);
    for (const mime of media) {
      expect(bufferKindFromSourceRead(res({ binary: true, mime: " " + mime.toUpperCase() }))).toBe("image");
      expect(bufferKindFromSourceRead(res({ binary: false, mime }))).toBe("text");
    }
    for (const mime of ["image/unregistered", "application/octet-stream", "image/png; charset=utf-8", "image/*"]) {
      expect(bufferKindFromSourceRead(res({ binary: true, mime }))).toBe("info");
    }
  });

  it.each(["image/x-icon", "image/vnd.microsoft.icon"])("opens %s icons in the image viewer", (mime) => {
    expect(bufferKindFromSourceRead(res({ binary: true, mime }))).toBe("image");
  });

  it("does not treat extension-only hints as image", () => {
    expect(isLockedImageMime("image/png")).toBe(true);
    expect(isLockedImageMime("application/octet-stream")).toBe(false);
  });
});

describe("info card copy", () => {
  it("uses distinct explanations for over-limit vs binary", () => {
    const binary = infoCardExplanation(infoCardVariant({ overLimit: false }));
    expect(binary).toBe(
      "This is a binary file. If you know it is BOM-less UTF-16 text, choose its byte order below.",
    );
  });

  it("names unsupported encoding and never calls it binary", () => {
    const v = infoCardVariant({
      overLimit: false,
      unsupportedEncodingDetected: "windows-1252",
    });
    expect(v).toBe("unsupported_encoding");
    expect(infoCardExplanation(v, "windows-1252")).toContain("windows-1252");
    expect(infoCardExplanation(v, "windows-1252")).not.toMatch(/binary/i);
    expect(infoCardExplanation(v, "unknown")).toContain(
      "unsupported or malformed text encoding",
    );
  });
});

describe("status chips", () => {
  it("shows encoding only when not plain utf-8", () => {
    expect(encodingChipLabel("utf-8")).toBeNull();
    expect(encodingChipLabel("utf-8-bom")).toBe("UTF-8 BOM");
    expect(encodingChipLabel("utf-16le")).toBe("UTF-16 LE");
    expect(encodingChipLabel("utf-16be")).toBe("UTF-16 BE");
    expect(encodingChipLabel(null)).toBeNull();
  });
});

describe("worker file identity", () => {
  for (const kind of FILE_BUFFER_KINDS) {
    it(`classifies ${kind} with a workspace key, a job, both or neither`, () => {
      const file = kind === "text" || kind === "image" || kind === "info";
      expect(isWorkerFileBuffer({ kind })).toBe(false);
      expect(isWorkerFileBuffer({ kind, workspaceKey: "workspace" })).toBe(file);
      expect(isWorkerFileBuffer({ kind, jobId: "job" })).toBe(file);
      expect(isWorkerFileBuffer({ kind, workspaceKey: "workspace", jobId: "job" })).toBe(file);
    });
  }
});
