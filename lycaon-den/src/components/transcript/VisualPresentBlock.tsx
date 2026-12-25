import { For, Show } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { VisualArtifact } from "../../api/types.ts";
import { useArtifactDedup } from "../../chat/visual/artifact-dedup-context.tsx";
import { KeyedIndex } from "../keyed-index.tsx";
import { visualPresentEntryKey } from "../../chat/visual/visual-artifact-canonical.ts";
import { TranscriptVisualSlot } from "./TranscriptVisualSlot.tsx";
import { ArtifactReferenceChip } from "./ArtifactReferenceChip.tsx";

type Props = {
  artifactIds: readonly string[];
  sessionId?: string | null;
  projectId?: string;
  client?: LycaonClient | null;
  rowKey: string;
};

/** Present strip. First site per id on this face is full. */
export function VisualPresentBlock(props: Props) {
  const dedup = useArtifactDedup();
  // A visual renders from its recorded producer facts; without them it is named, not guessed.
  const entries = () =>
    props.artifactIds
      .map((id) => id.trim())
      .filter(Boolean)
      .map((id): { id: string; artifact?: VisualArtifact } => {
        const meta = dedup?.metaFor(id);
        const site = dedup?.siteFor(id, "present");
        const mime = meta?.mime.trim() || site?.mime.trim() || "";
        const source = meta?.source ?? site?.source;
        if (!mime || !source) return { id };
        return {
          id,
          artifact: {
            id,
            mime,
            source,
            caption: meta?.caption || site?.caption || undefined,
            width: meta?.width,
            height: meta?.height,
          },
        };
      });
  const artifacts = (): VisualArtifact[] => entries().flatMap((entry) => (entry.artifact ? [entry.artifact] : []));
  const unrecorded = () => entries().filter((entry) => !entry.artifact).map((entry) => entry.id);
  return (
    <>
    <Show when={artifacts().length > 0}>
      <div
        class={["den-visual-present", {
          "den-visual-present--strip": artifacts().length >= 2,
        }]}
        data-testid="visual-present-block"
      >
        <KeyedIndex each={artifacts()} keyOf={(a) => a.id}>
          {(artifact) => (
            <TranscriptVisualSlot
              artifact={artifact()}
              sessionId={props.sessionId}
              projectId={props.projectId}
              client={props.client}
              entryKey={visualPresentEntryKey(props.rowKey, artifact().id)}
              prominent
            />
          )}
        </KeyedIndex>
      </div>
    </Show>
    <For each={unrecorded()}>
      {(id) => <ArtifactReferenceChip artifactId={id} face="present" />}
    </For>
    </>
  );
}
