import { ThemeIcon } from "../primitives/ThemeIcon.tsx";
import { For, Show, createEffect, createMemo, createSignal, flush, onCleanup, untrack } from "solid-js";
import { SessionModeSwitch } from "../chatview/SessionModeSwitch.tsx";
import { ASK_INPUT_HINT } from "../chatview/session-mode-copy.ts";
import { createHomeIdeaDraftMode } from "../../home/idea-draft-mode.ts";
import { createHomeComposition, type FrozenComposition } from "../../home/home-composition.ts";
import type { CompositionRecord } from "../../home/launch/home-launch-model.ts";
import type { SessionMode } from "../../api/types.ts";
import { createFadingInputHint } from "../../ui/fading-input-hint.ts";
import { PreflightNudge } from "./PreflightNudge.tsx";
import { AttentionBand } from "./AttentionBand.tsx";
import { PendingLaunches } from "./PendingLaunches.tsx";
import type { AttentionRow } from "../../api/types.ts";
import type { ProjectSummary } from "../../project/project-summary.ts";
import {
  ALL_PROJECTS_PAGE_SIZE,
  HOME_GRID_CAP,
  type HomeSection,
  type ProjectListSortDir,
  type ProjectListSortKey,
  nextProjectListSortDir,
  projectsForSection,
  sectionEmptyHint,
  sectionTitle,
  sortProjectSummaries,
} from "../../home/home-model.ts";
import { paginateSlice } from "../../list/pagination.ts";
import { chromeProps } from "../../styling/ui-chrome.ts";
import { type LoadState, errorOf, isLoaded, isResolved } from "../../store/load-state.ts";
import { confirmDestructive } from "../../platform/interaction/confirm-dialog.ts";
import { NoProviderCard } from "../NoProviderCard.tsx";
import {
  NO_PROVIDER_PREFLIGHT_CODE,
  type ProviderGap,
} from "../../notices/no-provider-card.ts";
import { Scrollport } from "../primitives/Scrollport.tsx";
import { surfaceRevealDom, useSurfaceReveal } from "../../ui/surface-reveal.ts";
import { TablePager } from "../list/TablePager.tsx";
import { ProjectCard } from "./ProjectCard.tsx";
import { ShowLatest } from "../primitives/ShowLatest.tsx";
import { ProjectListRow } from "./ProjectListRow.tsx";
import { BrowseChrome } from "../browse/BrowseChrome.tsx";
import { BrowseOverflowMenu } from "../browse/BrowseOverflowMenu.tsx";
import { DenButton } from "../primitives/DenButton.tsx";
import { DenCheckboxControl } from "../primitives/DenCheckbox.tsx";
import { ChromeDragSurface } from "../shell/ChromeDragSurface.tsx";
import { registerChatDrop, type DroppedItem } from "../../platform/files/file-drop.ts";
import type { HomeStartsClient } from "../../api/http-capabilities/home-starts.ts";
import { useResidentPresence } from "../../ui/resident-presence-context.tsx";
import {
  ATTACHMENT_PROVIDER_SEND_HINT,
  attachPastedFiles,
} from "../../chat/composer/composer-attachments.ts";
import { webkitAtspiWorkaroundActive } from "../../platform/desktop/webkit-atspi-workaround.ts";
import { isImeComposition } from "../../platform/interaction/ime-composition.ts";

const IDEA_HINT = "Describe your idea…";
import {
  HOME_IDEA_DROP_AFFORDANCE,
  homeIdeaChipDetail,
  homeIdeaChipGlyph,
  intakeHomeIdeaDrop,
  revokeHomeIdeaAttachment,
} from "../../home/idea-attachments.ts";

type Props = {
  summaries: ProjectSummary[];
  section: HomeSection;
  /** Registry read lifecycle; empty-state and teaching copy require a settled load. */
  registry: LoadState<null>;
  /** Which half of the model config is missing, when either is. */
  providerGap?: ProviderGap;
  onOpenProviders?: () => void;
  onOpenDiagnostics?: () => void;
  preparationClient?: Pick<HomeStartsClient, "prepareHomeStart"> | null;
  /** Opens the submitted idea as its chat; returns once the chat is foreground. */
  onSubmitIdea: (draft: FrozenComposition & { mode: SessionMode }) => void;
  /** The last saved composition, restored into an empty Home. */
  restoredComposition?: () => CompositionRecord | undefined;
  /** Reopens a submitted idea that has not reached its chat. */
  onOpenLaunch?: (launchId: string) => void;
  onOpenFolder: () => void;
  onCloneRepo: () => void;
  onOpenProject: (id: string) => void;
  onToggleStar: (id: string, starred: boolean) => void;
  onRename: (id: string, name: string) => void;
  onAttachFolder: (id: string) => void;
  onPromote: (id: string) => void;
  onDelete: (id: string, opts?: { confirmed?: boolean }) => void;
  /** Blocked chats across every project; empty renders nothing. */
  attentionRows?: readonly AttentionRow[];
  onOpenAttention?: (row: AttentionRow) => void;
  onShowAllProjects?: () => void;
};

/** The idea field grows inside its scroll host, which caps it at about five lines. */
const MIN_IDEA_HEIGHT_PX = 21; // one line at 14px / 1.45

function autoGrowIdea(el: HTMLTextAreaElement | undefined): void {
  if (!el) return;
  // Wait for a usable stage width before measuring.
  if (el.clientWidth === 0) return;
  el.style.height = "auto";
  el.style.height = `${Math.max(el.scrollHeight, MIN_IDEA_HEIGHT_PX)}px`;
  el.style.overflowY = "hidden";
}

function confirmBulkDelete(count: number): Promise<boolean> {
  return confirmDestructive({
    message: `Delete ${count} projects? This cannot be undone.`,
    title: "Delete projects",
    okLabel: `Delete ${count}`,
  });
}

function sortGlyph(active: boolean, direction: ProjectListSortDir): string {
  if (!active) return "";
  return direction === "asc" ? "↑" : "↓";
}

export function HomeView(props: Props) {
  const [dragActive, setDragActive] = createSignal(false);
  const residentPresence = useResidentPresence();
  let ideaModeAccessor: () => SessionMode | undefined = () => undefined;
  const composition = createHomeComposition({ mode: () => ideaModeAccessor() });
  const idea = composition.text;
  const setIdea = composition.setText;
  const ideaAttachments = composition.attachments;
  const setIdeaAttachments = composition.setAttachments;
  const hasIdeaDraft = () => Boolean(idea() || ideaAttachments().length);
  const ideaMode = createHomeIdeaDraftMode(() => residentPresence() === "active", hasIdeaDraft);
  ideaModeAccessor = ideaMode.mode;
  createEffect(() => [residentPresence(), ideaMode.mode(), props.preparationClient] as const, ([presence, mode, client]) => {
    if (presence === "active" && mode && client) {
      const controller = new AbortController();
      void client.prepareHomeStart({ mode }, controller.signal).catch((err) => {
        if (!controller.signal.aborted) console.debug("[home] prefix preparation unavailable", err);
      });
      return () => controller.abort();
    }
  });
  const ideaHint = createFadingInputHint(
    () => ideaMode.mode() === "ask" ? ASK_INPUT_HINT : IDEA_HINT,
    () => residentPresence() === "active" && !idea(),
  );
  const [listPage, setListPage] = createSignal(0);
  const [listSortKey, setListSortKey] = createSignal<ProjectListSortKey>("updated");
  const [listSortDir, setListSortDir] = createSignal<ProjectListSortDir>("desc");
  const [selected, setSelected] = createSignal<Set<string>>(new Set<string>());
  const [providerDismissed, setProviderDismissed] = createSignal(false);
  let ideaRef: HTMLTextAreaElement | undefined;
  let selectAllRef: HTMLInputElement | undefined;
  let frameRef: HTMLElement | undefined;
  const summaryById = createMemo(() => new Map(props.summaries.map((project) => [project.id, project])));
  const rows = () => projectsForSection(props.summaries, props.section);
  // First-run guidance requires a settled empty registry.
  const teaching = () =>
    isLoaded(props.registry) &&
    props.summaries.length === 0 &&
    (props.section === "recents" || props.section === "all");
  const registryFailed = () => errorOf(props.registry) !== undefined;
  const sortedAllRows = () =>
    sortProjectSummaries(rows(), listSortKey(), listSortDir());
  const allPaged = () =>
    paginateSlice(sortedAllRows(), listPage(), ALL_PROJECTS_PAGE_SIZE);
  const selectedCount = () => selected().size;
  const pageIds = () => allPaged().slice.map((p) => p.id);
  const pageSelectedCount = () => pageIds().filter((id) => selected().has(id)).length;
  const pageAllSelected = () => {
    const ids = pageIds();
    return ids.length > 0 && ids.every((id) => selected().has(id));
  };

  const toggleListSort = (key: ProjectListSortKey) => {
    setListSortDir(nextProjectListSortDir(listSortKey(), key, listSortDir()));
    setListSortKey(key);
    setListPage(0);
  };

  createEffect(() => props.section === "all" ? rows() : null, (allRows) => {
    if (!allRows) {
      setListPage(0);
      setSelected(new Set<string>());
      return;
    }
    const pageCount = Math.max(1, Math.ceil(allRows.length / ALL_PROJECTS_PAGE_SIZE));
    setListPage((page) => Math.min(page, pageCount - 1));
    const alive = new Set(allRows.map((row) => row.id));
    setSelected((prev) => {
      let changed = false;
      const next = new Set<string>();
      for (const id of prev) {
        if (alive.has(id)) next.add(id);
        else changed = true;
      }
      return changed ? next : prev;
    });
  });

  createEffect(() => props.section === "all" && pageSelectedCount() > 0 && !pageAllSelected(), (partial) => {
    if (selectAllRef) selectAllRef.indeterminate = partial;
  }, { schedule: true });

  const boot = useSurfaceReveal({
    ready: () => isResolved(props.registry),
  });
  const bootAttrs = () => surfaceRevealDom(boot);

  // Re-measure after the stage becomes visible.
  createEffect(() => [idea(), boot.ready()], () => autoGrowIdea(ideaRef), { schedule: true });

  let disposed = false;
  let clearEpoch = 0;
  // Serialized so a burst of drops sees the caps it actually lands against.
  let intakeQueue: Promise<void> = Promise.resolve();
  const appendDroppedItems = (items: readonly DroppedItem[]) => {
    if (items.length === 0) return;
    const targetCompositionId = untrack(composition.id);
    const targetClearEpoch = clearEpoch;
    intakeQueue = intakeQueue
      .then(async () => {
        if (disposed || untrack(composition.id) !== targetCompositionId || clearEpoch !== targetClearEpoch) {
          return;
        }
        const added = await intakeHomeIdeaDrop(items, untrack(ideaAttachments));
        if (disposed || untrack(composition.id) !== targetCompositionId || clearEpoch !== targetClearEpoch) {
          for (const item of added) revokeHomeIdeaAttachment(item);
          return;
        }
        if (added.length > 0) setIdeaAttachments((prev) => [...prev, ...added]);
      })
      .catch(() => undefined);
  };

  const removeIdeaAttachment = (id: string) => {
    flush(() => {
      setIdeaAttachments((prev) => {
        const victim = prev.find((item) => item.id === id);
        if (victim) revokeHomeIdeaAttachment(victim);
        return prev.filter((item) => item.id !== id);
      });
    });
    if (!hasIdeaDraft()) ideaMode.clear();
  };

  const clearIdeaAttachments = () => {
    clearEpoch += 1;
    composition.clearAttachments();
  };

  // Home stays mounted while hidden; it takes window drops only while presented.
  createEffect(residentPresence, (presence) => {
    if (presence === "idle") return;
    return registerChatDrop({
      htmlTarget: frameRef,
      onDragActive: (active) => setDragActive(active),
      onDrop: (event) => {
        setDragActive(false);
        appendDroppedItems(event.items);
      },
    });
  }, { schedule: true });

  createEffect(() => props.restoredComposition?.(), (saved) => {
    void untrack(() => composition.restore(saved, ideaMode.select));
  });

  onCleanup(() => {
    disposed = true;
    for (const item of untrack(ideaAttachments)) revokeHomeIdeaAttachment(item);
  });

  // A rejected chip travels with the idea; the chat asks for it to be fixed.
  const canSubmit = () =>
    ideaMode.mode() !== undefined &&
    (idea().trim().length > 0 || ideaAttachments().length > 0);

  /** Hands the idea to its chat in the same reactive update that clears Home. */
  const submit = () => {
    // Enter may follow an input or mode selection before Solid publishes it.
    flush();
    const mode = ideaMode.mode();
    if (!mode || !canSubmit()) return;
    const frozen = flush(() => {
      const draft = composition.take();
      ideaMode.clear();
      return draft;
    });
    props.onSubmitIdea({ ...frozen, text: frozen.text.trim(), mode });
  };

  const deleteOne = (id: string) => {
    props.onDelete(id);
  };

  const toggleSelect = (id: string, on: boolean) => {
    setSelected((prev) => {
      const next = new Set(prev);
      if (on) next.add(id);
      else next.delete(id);
      return next;
    });
  };

  const toggleSelectPage = () => {
    const ids = pageIds();
    setSelected((prev) => {
      const next = new Set(prev);
      if (pageAllSelected()) {
        for (const id of ids) next.delete(id);
      } else {
        for (const id of ids) next.add(id);
      }
      return next;
    });
  };

  const selectAllProjects = () => {
    setSelected(new Set(rows().map((r) => r.id)));
  };

  const clearSelection = () => setSelected(new Set<string>());

  const bulkStar = (starred: boolean) => {
    for (const id of selected()) props.onToggleStar(id, starred);
  };

  let bulkDeleting = false;

  const bulkDelete = async () => {
    if (bulkDeleting) return;
    const ids = [...selected()];
    const firstId = ids[0];
    if (ids.length === 1 && firstId !== undefined) {
      props.onDelete(firstId);
      setSelected((prev) => {
        const next = new Set(prev);
        next.delete(firstId);
        return next;
      });
      return;
    }
    if (ids.length === 0) return;
    bulkDeleting = true;
    try {
      if (!(await confirmBulkDelete(ids.length))) return;
      for (const id of ids) props.onDelete(id, { confirmed: true });
      setSelected((prev) => {
        const next = new Set(prev);
        for (const id of ids) next.delete(id);
        return next;
      });
    } finally {
      bulkDeleting = false;
    }
  };

  return (
    <section
      ref={frameRef}
      class={["home-view-frame", bootAttrs().classList]}
      data-boot={bootAttrs()["data-boot"]}
      data-testid="home-view"
      aria-busy={bootAttrs()["aria-busy"] ? "true" : "false"}
      aria-hidden={bootAttrs()["aria-hidden"] ? "true" : "false"}
      inert={bootAttrs().inert}
    >
      <Show when={dragActive()}>
        <div
          class="den-chat-drop-overlay"
          data-testid="home-drop-overlay"
          aria-hidden="true"
        >
          <p class="den-chat-drop-overlay__affordance">
            {HOME_IDEA_DROP_AFFORDANCE}
          </p>
        </div>
      </Show>
      <Scrollport class="home-view" contentClass="home-view__content">
        <ChromeDragSurface class="home-view__chrome-drag" />
        {/* Contextual cards share one Home column. */}
        <div class="home-view__notices" data-testid="home-notices">
          <Show when={!providerDismissed() ? props.providerGap : undefined} keyed>
            {(gap) => (
              <NoProviderCard
                gap={gap}
                onOpenProviders={() => props.onOpenProviders?.()}
                onDismiss={() => setProviderDismissed(true)}
              />
            )}
          </Show>
          {/* The provider card controls its readiness code. */}
          <PreflightNudge
            statedElsewhere={
              props.providerGap ? [NO_PROVIDER_PREFLIGHT_CODE] : []
            }
            onOpenDiagnostics={
              props.onOpenDiagnostics
                ? () => props.onOpenDiagnostics?.()
                : undefined
            }
          />
        </div>
        <PendingLaunches onOpen={(id) => props.onOpenLaunch?.(id)} />
        {/* Attention precedes new work. */}
        <AttentionBand
          rows={props.attentionRows ?? []}
          onOpen={(row) => props.onOpenAttention?.(row)}
        />
        <div class="home-view__idea">
          <div class="home-view__idea-row">
            <span class="home-view__idea-icon" aria-hidden="true">
              <ThemeIcon slot="sparkle" size={17} />
            </span>
            <Scrollport class="home-view__idea-scroll" eager>
              {/* The WebKitGTK AT-SPI workaround draws the hint instead of a placeholder. */}
              <Show when={webkitAtspiWorkaroundActive() && !idea()}>
                <span class="home-view__idea-hint" data-hint-out={ideaHint.out() ? "" : undefined} aria-hidden="true">
                  {ideaHint.text()}
                </span>
              </Show>
              <textarea
                ref={ideaRef}
                class="home-view__idea-input"
                data-testid="home-idea-input"
                rows={1}
                placeholder={webkitAtspiWorkaroundActive() ? undefined : ideaHint.text()}
                data-hint-out={ideaHint.out() ? "" : undefined}
                aria-label={webkitAtspiWorkaroundActive() ? (ideaMode.mode() === "ask" ? "Ask a question" : "Describe your idea") : undefined}
                value={idea()}
                onInput={(e) => {
                  const cleared = Boolean(idea()) && !e.currentTarget.value;
                  setIdea(e.currentTarget.value);
                  if (cleared && ideaAttachments().length === 0) ideaMode.clear();
                  autoGrowIdea(e.currentTarget);
                }}
                onPaste={(e) => {
                  attachPastedFiles(e, (files) =>
                    appendDroppedItems(files.map((file) => ({ source: "file" as const, file }))));
                }}
                onKeyDown={(e) => {
                  if (isImeComposition(e)) return;
                  if (e.key === "Enter" && !e.shiftKey) {
                    e.preventDefault();
                    if (!e.repeat) submit();
                  }
                }}
              />
            </Scrollport>
            <ShowLatest when={ideaMode.mode()}>
              {(mode) => <SessionModeSwitch mode={mode()} onSelect={ideaMode.select} />}
            </ShowLatest>
            <button
              type="button"
              class="home-view__idea-send"
              data-testid="home-idea-send"
              disabled={!canSubmit()}
              aria-label="Start"
              onClick={() => submit()}
            >
              <ThemeIcon slot="upload" size={16} />
            </button>
          </div>
          <Show when={ideaAttachments().length > 0}>
            <div class="den-composer-attach-note">
              <span data-testid="home-idea-attach-count">
                {ideaAttachments().length === 1
                  ? "1 attached"
                  : `${ideaAttachments().length} attached`}
              </span>
              <span class="den-composer-attach-note-hint">
                {ATTACHMENT_PROVIDER_SEND_HINT}
              </span>
              <button
                type="button"
                class="den-composer-attach-clear"
                data-testid="home-idea-attach-clear"
                onClick={() => {
                  clearIdeaAttachments();
                  if (!idea()) ideaMode.clear();
                }}
              >
                Clear all
              </button>
            </div>
            <Scrollport
              class="den-composer-chip-rail"
              contentAs="ul"
              contentClass="den-composer-chip-list"
              content={{ "data-testid": "home-idea-attachment-chips" }}
            >
              <For each={ideaAttachments()}>
                {(att) => (
                  <li
                    class={["den-composer-chip", { "den-composer-chip--reject": att.kind === "reject" }]}
                    data-testid="home-idea-attachment-chip"
                    data-kind={att.kind}
                    data-tip={
                      homeIdeaChipDetail(att)
                        ? `${att.name} · ${homeIdeaChipDetail(att)}`
                        : att.name
                    }
                    data-tip-when-clipped=".den-composer-chip-label, .den-composer-chip-detail"
                  >
                    <Show
                      when={
                        att.kind === "web-file" && att.previewUrl
                          ? att.previewUrl
                          : undefined
                      }
                      keyed
                      fallback={
                        <span class="den-composer-chip-glyph" aria-hidden="true">
                          {homeIdeaChipGlyph(att)}
                        </span>
                      }
                    >
                      {(url) => (
                        <img
                          class="den-composer-chip-thumb"
                          src={url}
                          alt={att.name}
                        />
                      )}
                    </Show>
                    <span class="den-composer-chip-label">{att.name}</span>
                    <Show when={homeIdeaChipDetail(att)}>
                      <span class="den-composer-chip-detail">
                        {homeIdeaChipDetail(att)}
                      </span>
                    </Show>
                    <button
                      type="button"
                      class="den-composer-chip-remove"
                      data-testid="home-idea-attachment-remove"
                      aria-label={`Remove ${att.name}`}
                      onClick={() => removeIdeaAttachment(att.id)}
                    >
                      ×
                    </button>
                  </li>
                )}
              </For>
            </Scrollport>
          </Show>
        </div>

        <div class="home-view__doors" data-testid="home-doors">
          <div class="home-view__doors-divider">
            <span class="home-view__doors-line" aria-hidden="true" />
            <span class="home-view__doors-label">or work with code you already have</span>
            <span class="home-view__doors-line" aria-hidden="true" />
          </div>
          <div class="home-view__doors-actions">
            <button
              type="button"
              class="home-view__door"
              data-testid="home-open-folder"
              onClick={() => props.onOpenFolder()}
            >
              <ThemeIcon slot="open-folder" size={15} />
              Open a folder…
            </button>
            <button
              type="button"
              class="home-view__door"
              data-testid="home-clone-repo"
              onClick={() => props.onCloneRepo()}
            >
              <ThemeIcon slot="clone-repo" size={15} />
              Clone a repo…
            </button>
          </div>
        </div>

        <Show when={!teaching()}>
          <div class="home-view__section-head" {...chromeProps()}>
            <span class="home-view__section-title">{sectionTitle(props.section)}</span>
            <Show when={rows().length > 0}>
              <span class="home-view__section-count">{rows().length}</span>
            </Show>
          </div>
        </Show>

        <Show
          when={rows().length > 0}
          fallback={
            <div class="home-view__empty-pane" data-testid="home-empty-pane">
              <Show
                when={teaching()}
                fallback={
                  <p class="home-view__empty" data-testid="home-empty">
                    {registryFailed()
                      ? "Couldn’t load your projects. They’re still there — retry from the sidebar or restart the app."
                      : isLoaded(props.registry)
                        ? sectionEmptyHint(props.section)
                        : "Loading projects…"}
                  </p>
                }
              >
                <TeachingCTA />
              </Show>
            </div>
          }
        >
          <Show
            when={props.section === "all"}
            fallback={
              <div class="home-view__grid" data-testid="home-grid">
                <For each={rows().slice(0, HOME_GRID_CAP).map((project) => project.id)}>
                  {(id) => (
                    <ShowLatest when={summaryById().get(id)}>
                      {(project) => (
                        <ProjectCard
                          project={project()}
                          onOpen={(id) => props.onOpenProject(id)}
                          onToggleStar={(id, s) => props.onToggleStar(id, s)}
                          onRename={(id, n) => props.onRename(id, n)}
                          onAttachFolder={(id) => props.onAttachFolder(id)}
                          onPromote={(id) => props.onPromote(id)}
                          onDelete={(id) => void deleteOne(id)}
                        />
                      )}
                    </ShowLatest>
                  )}
                </For>
                <Show when={rows().length > HOME_GRID_CAP}>
                  <button
                    type="button"
                    class="home-grid-overflow"
                    data-testid="home-grid-overflow"
                    onClick={() => props.onShowAllProjects?.()}
                  >
                    Show all {rows().length} projects
                  </button>
                </Show>
              </div>
            }
          >
            <div class="den-list-panel" data-testid="home-list">
              <div class="den-list-head">
                <label class="project-list-check">
                  <DenCheckboxControl
                    ref={selectAllRef}
                    checked={pageAllSelected()}
                    aria-label="Select all on this page"
                    data-testid="home-list-select-page"
                    onChange={toggleSelectPage}
                  />
                </label>
                <span class="den-list-head-glyph" aria-hidden="true" />
                <button
                  type="button"
                  class={["den-list-sort", { "den-list-sort--active": listSortKey() === "name" }]}
                  aria-sort={
                    listSortKey() === "name"
                      ? listSortDir() === "asc"
                        ? "ascending"
                        : "descending"
                      : "none"
                  }
                  data-testid="home-list-sort-name"
                  onClick={() => toggleListSort("name")}
                >
                  Name
                  <span class="den-list-sort-glyph" aria-hidden="true">
                    {sortGlyph(listSortKey() === "name", listSortDir())}
                  </span>
                </button>
                <button
                  type="button"
                  class={["den-list-sort den-list-sort--activity", { "den-list-sort--active": listSortKey() === "updated" }]}
                  aria-sort={
                    listSortKey() === "updated"
                      ? listSortDir() === "asc"
                        ? "ascending"
                        : "descending"
                      : "none"
                  }
                  data-testid="home-list-sort-updated"
                  onClick={() => toggleListSort("updated")}
                >
                  Updated
                  <span class="den-list-sort-glyph" aria-hidden="true">
                    {sortGlyph(listSortKey() === "updated", listSortDir())}
                  </span>
                </button>
                <span class="den-list-head-actions" aria-hidden="true" />
              </div>
              <Show when={selectedCount() > 0}>
                <BrowseChrome
                  variant="embed"
                  testId="home-list-toolbar"
                  overflow={
                    <BrowseOverflowMenu
                      testId="home-list-overflow"
                      items={[
                        {
                          label: "Delete",
                          danger: true,
                          testId: "home-list-bulk-delete",
                          onSelect: () => void bulkDelete(),
                        },
                      ]}
                    />
                  }
                  chips={
                    <>
                      <Show when={selectedCount() < rows().length}>
                        <DenButton
                          variant="ghost"
                          compact
                          data-testid="home-list-select-all"
                          onClick={selectAllProjects}
                        >
                          Select all {rows().length}
                        </DenButton>
                      </Show>
                      <DenButton
                        variant="ghost"
                        compact
                        data-testid="home-list-bulk-star"
                        onClick={() => bulkStar(true)}
                      >
                        Star
                      </DenButton>
                      <DenButton
                        variant="ghost"
                        compact
                        data-testid="home-list-bulk-unstar"
                        onClick={() => bulkStar(false)}
                      >
                        Unstar
                      </DenButton>
                      <DenButton
                        variant="ghost"
                        compact
                        data-testid="home-list-clear-selection"
                        onClick={clearSelection}
                      >
                        Clear
                      </DenButton>
                    </>
                  }
                  meta={
                    <span>
                      {selectedCount()} selected
                    </span>
                  }
                />
              </Show>
              <ul class="den-list">
                <For each={allPaged().slice.map((project) => project.id)}>
                  {(id) => (
                    <ShowLatest when={summaryById().get(id)}>
                      {(project) => (
                        <ProjectListRow
                          project={project()}
                          selected={selected().has(id)}
                          onToggleSelect={toggleSelect}
                          onOpen={(id) => props.onOpenProject(id)}
                          onToggleStar={(id, s) => props.onToggleStar(id, s)}
                          onRename={(id, n) => props.onRename(id, n)}
                          onAttachFolder={(id) => props.onAttachFolder(id)}
                          onPromote={(id) => props.onPromote(id)}
                          onDelete={(id) => void deleteOne(id)}
                        />
                      )}
                    </ShowLatest>
                  )}
                </For>
              </ul>
              <TablePager
                page={listPage()}
                pageSize={ALL_PROJECTS_PAGE_SIZE}
                total={allPaged().total}
                onPageChange={setListPage}
                testId="home-list-pager"
              />
            </div>
          </Show>
        </Show>
      </Scrollport>
    </section>
  );
}

function TeachingCTA() {
  const steps = [
    {
      title: "Describe it",
      body: "Tell us what you want to build or change.",
    },
    {
      title: "Painted Wolf builds",
      body: "It scaffolds, edits, and runs tests while you steer.",
    },
    {
      title: "Save as a project",
      body: "Like where it's going? Save to a folder and pick up anytime.",
    },
  ];
  return (
    <div class="home-view__teach" data-testid="home-teaching">
      <div class="home-view__teach-intro">
        <h2 class="home-view__teach-heading">Hello!</h2>
        <p class="home-view__teach-lede">
          Start with an idea or open a folder.
        </p>
      </div>
      <ol class="home-view__teach-list">
        <For each={steps}>
          {(s, i) => (
            <li>
              <div class="home-view__teach-step">
                <span class="home-view__teach-num" aria-hidden="true">
                  {i() + 1}
                </span>
                <div class="home-view__teach-copy">
                  <p class="home-view__teach-title">{s.title}</p>
                  <p class="home-view__teach-body">{s.body}</p>
                </div>
              </div>
            </li>
          )}
        </For>
      </ol>
    </div>
  );
}
