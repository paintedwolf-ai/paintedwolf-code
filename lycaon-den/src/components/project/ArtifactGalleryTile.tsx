import {
  Show,
  createEffect,
  createMemo,
  createSignal,
  onCleanup,
} from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { ArtifactListItem } from "../../api/types.ts";
import { addToChat } from "../../chat/composer/add-to-chat.ts";
import { startChatAttachmentDrag } from "../../chat/composer/chat-attachment-drag.ts";
import {
  artifactPreview,
  type ArtifactPreview,
} from "../../chat/visual/frame-archive-preview.ts";
import { isVisualVideoMime } from "../../chat/visual/visual-artifact-model.ts";
import { referenceImpactSentence } from "../../files/components/artifact-reference-impact.ts";
import { formatRelativeTime } from "../../time/time-copy.ts";
import { contextAction } from "../context-actions.ts";
import { ContextMenu, type ContextMenuAnchor } from "../ContextMenu.tsx";
import { artifactSourceLabel, shortChatLabel } from "./project-artifacts-filter.ts";

export type ArtifactGalleryTileProps = {
  item: ArtifactListItem;
  index: number;
  total: number;
  projectId: string;
  client: LycaonClient;
  onOpen: (index: number) => void;
  onSrc: (artifactId: string, src: string | null) => void;
  onRequestDelete: (item: ArtifactListItem) => void;
};

export function ArtifactGalleryTile(props: ArtifactGalleryTileProps) {
  const caption = () => props.item.caption?.trim() || "";
  const artifactId = () => props.item.id.trim();
  const isVideo = () => isVisualVideoMime(props.item.mime);
  let activePreview: ArtifactPreview | null = null;
  let reportedId = "";

  onCleanup(() => {
    activePreview?.release();
    activePreview = null;
    if (reportedId) props.onSrc(reportedId, null);
  });

  const [revealed, setRevealed] = createSignal(false, { ownedWrite: true });
  const [menu, setMenu] = createSignal<ContextMenuAnchor | null>(null);
  const request = createMemo(() => {
    const id = artifactId();
    const sid = props.item.session_id.trim();
    const hash = props.item.content_hash?.trim() ?? "";
    return sid && id ? { id, sid, hash, client: props.client } : null;
  }, { equals: (a, b) => a?.id === b?.id && a?.sid === b?.sid && a?.hash === b?.hash && a?.client === b?.client });

  const [src, setSrc] = createSignal<string | null>(null);
  const [loadFailed, setLoadFailed] = createSignal(false);
  const [decodeFailed, setDecodeFailed] = createSignal(false);

  const settlePreview = (id: string, preview: ArtifactPreview | null, failed = false) => {
    const previous = activePreview;
    activePreview = preview?.src ? preview : null;
    setLoadFailed(failed);
    setDecodeFailed(preview !== null && !preview.src);
    setSrc(activePreview?.src ?? null);
    if (!previous || !activePreview) setRevealed(false);
    if (reportedId && (!activePreview || reportedId !== id)) props.onSrc(reportedId, null);
    reportedId = activePreview ? id : "";
    if (activePreview) props.onSrc(id, activePreview.src);
    if (preview && !activePreview) preview.release();
    previous?.release();
  };

  createEffect(request, (target) => {
    if (!target) {
      settlePreview("", null);
      return;
    }
    // Keep the existing preview visible while the new bytes load.
    let current = true;
    void target.client.getSessionArtifact(target.sid, target.id)
      .then(artifactPreview)
      .then(
        (preview) => {
          if (current) settlePreview(target.id, preview);
          else preview.release();
        },
        () => { if (current) settlePreview(target.id, null, true); },
      );
    return () => { current = false; };
  });

  const markReady = () => setRevealed(true);
  const markDecodeFailed = () => {
    setDecodeFailed(true);
    setRevealed(false);
  };
  const createdLabel = () => {
    const ms = Date.parse(props.item.created_at);
    return Number.isFinite(ms) ? formatRelativeTime(ms) : "";
  };

  const chatRef = () => {
    const projectId = props.projectId.trim();
    const id = artifactId();
    if (!projectId || !id || isVideo()) return null;
    return {
      kind: "artifact" as const,
      projectId,
      artifactId: id,
      name: caption() || id,
      previewUrl: src() ?? undefined,
    };
  };

  const onAddToChat = () => {
    const ref = chatRef();
    if (ref) void addToChat(ref);
  };

  return (
    <figure
      class={["den-transcript-visual project-artifacts-tile", { "den-transcript-visual--ready": revealed() }]}
      data-testid="project-artifact-tile"
      data-artifact-id={artifactId()}
      data-artifact-source={props.item.source}
      draggable={chatRef() ? "true" : undefined}
      onDragStart={(event) => startChatAttachmentDrag(event, chatRef())}
      onContextMenu={(e) => {
        const projectId = props.projectId.trim();
        if (!projectId || !artifactId()) return;
        e.preventDefault();
        e.stopPropagation();
        setMenu({ x: e.clientX, y: e.clientY });
      }}
    >
      <button
        type="button"
        class="den-transcript-visual__frame"
        aria-label={
          caption()
            ? `Enlarge ${caption()}`
            : `Enlarge visual ${props.index + 1} of ${props.total}`
        }
        aria-haspopup="dialog"
        aria-busy={!revealed() && !loadFailed() && !decodeFailed() ? "true" : "false"}
        disabled={!src() || !revealed()}
        onClick={() => props.onOpen(props.index)}
      >
        <Show when={src()}>
          {(url) => (
            <Show
              when={isVideo()}
              fallback={
                <img
                  src={url()}
                  alt={caption() || `Visual ${props.index + 1}`}
                  class="den-transcript-visual__img"
                  ref={(el) => {
                    if (el?.complete && el.naturalWidth > 0) markReady();
                  }}
                  onLoad={markReady}
                  onError={markDecodeFailed}
                />
              }
            >
              <video
                src={url()}
                class="den-transcript-visual__img"
                muted
                preload="metadata"
                onLoadedData={markReady}
                onError={markDecodeFailed}
              />
            </Show>
          )}
        </Show>
      </button>
      <Show when={loadFailed() || decodeFailed()}>
        <p role="status" data-testid="project-artifact-load-error">
          This artifact could not be loaded.
        </p>
      </Show>
      <figcaption class="project-artifacts-tile__meta">
        <Show when={caption()}>
          {(text) => (
            <span class="project-artifacts-tile__caption">{text()}</span>
          )}
        </Show>
        <span
          class="project-artifacts-tile__source"
          data-testid="project-artifact-source-badge"
        >
          {artifactSourceLabel(props.item.source)}
        </span>
        <span class="project-artifacts-tile__chat">
          {shortChatLabel(props.item.session_id)}
        </span>
        <Show when={createdLabel()}>
          {(label) => (
            <span class="project-artifacts-tile__when">{label()}</span>
          )}
        </Show>
      </figcaption>
      <Show when={menu()} keyed>
        {(anchor) => (
          <ContextMenu
            anchor={anchor}
            items={[
              {
                label: caption() || "Artifact",
                header: true,
                description:
                  referenceImpactSentence(props.item) || "Nothing refers to it.",
                testId: "menu-artifact-header",
              },
              contextAction("addToChat", {
                testId: "menu-add-to-chat",
                disabled: isVideo(),
                onSelect: onAddToChat,
              }),
              { separator: true },
              contextAction("deleteArtifact", {
                testId: "menu-delete-artifact",
                onSelect: () => props.onRequestDelete(props.item),
              }),
            ]}
            onDismiss={() => setMenu(null)}
          />
        )}
      </Show>
    </figure>
  );
}
