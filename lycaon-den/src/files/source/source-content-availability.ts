import { formatSourceBytes } from "../../components/source/editor/source-editor-model.ts";
import type { SourceComparison } from "../../api/types.ts";
import { SOURCE_CONTENT_AVAILABILITY } from "../../api/vocab.generated.ts";

type SourceContentAvailability = NonNullable<
  SourceComparison["after"]
>["availability"];

/** One comparison side as the host reports it. */
export type ContentSide = {
  availability: SourceContentAvailability;
  reason?: string | null;
  sizeBytes?: number | null;
};

/**
 * Why a side's text is not shown. Expected boundaries (size, binary, directory)
 * are `info`; a side the host could not produce is an `error`.
 */
export type ContentNotice = {
  tone: "info" | "error";
  message: string;
};

export function sourceContentNotice(side: ContentSide): ContentNotice | null {
  switch (side.availability) {
    case SOURCE_CONTENT_AVAILABILITY.AVAILABLE:
    case SOURCE_CONTENT_AVAILABILITY.ABSENT:
      return null;
    case SOURCE_CONTENT_AVAILABILITY.NOT_CAPTURED:
      if (side.reason === "content_too_large") {
        return {
          tone: "info",
          message: side.sizeBytes == null
            ? "This version was too large to keep."
            : `This version was too large to keep (${formatSourceBytes(side.sizeBytes)}).`,
        };
      }
      return { tone: "info", message: "Content was not captured for this version." };
    case SOURCE_CONTENT_AVAILABILITY.BINARY:
      return { tone: "info", message: "This version is binary and can’t be shown as text." };
    case SOURCE_CONTENT_AVAILABILITY.DIRECTORY:
      return { tone: "info", message: "This version is a directory." };
    case SOURCE_CONTENT_AVAILABILITY.UNRESOLVED:
      return { tone: "error", message: "Content for this version is unresolved." };
    case SOURCE_CONTENT_AVAILABILITY.UNAVAILABLE:
      return { tone: "error", message: "Content for this version is unavailable." };
  }
  return { tone: "error", message: "Content for this version is unavailable." };
}

export function sourceContentIsReadable(
  availability: SourceContentAvailability,
): boolean {
  return sourceContentNotice({ availability }) == null;
}
