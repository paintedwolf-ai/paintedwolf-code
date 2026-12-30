import { editorLineLayoutPref, saveEditorLineLayout } from "../../settings/editor/editor-prefs.ts";
import { ShowLatest } from "../../components/primitives/ShowLatest.tsx";
import { Show, createSignal, onCleanup } from "solid-js";
import type { JSX } from "@solidjs/web";
import type { EditorView } from "@codemirror/view";
import type { ProjectRoot } from "../../api/types.ts";
import { bindChromeContextMenu } from "../../components/context-menu-open.ts";
import type { ContextMenuAnchor, ContextMenuItem } from "../../components/ContextMenu.tsx";
import { copyPathMenuItems } from "../../components/copy-path-menu-items.ts";
import type { SourceReaderHandle } from "../../components/source/reader/SourceReader.tsx";
import { openEditorFind, openEditorGotoLine, openEditorReplace } from "../../components/source/editor/codemirror-theme.ts";
import { openFind } from "../../find/find-controller.ts";
import { findBarDisclosure, gotoLineBarDisclosure } from "../../find/command-bar-disclosure.ts";
import { invokeCommand } from "../../shortcuts/dispatcher.ts";
import { reportSurfaceFailure } from "../../notices/surface-failure.ts";
import { writeClipboardText } from "../../utils/clipboard.ts";
import { absolutePathForBuffer } from "../components/project-files-model.ts";
import type { FileBuffer } from "../documents/files-buffer-state.ts";
import { filesBufferText } from "../documents/files-buffer-state.ts";
import { filesEditorFindMenuItems, filesEditorGotoMenuItems, type FilesEditorToolbarMenuKind } from "./files-editor-toolbar-menus.ts";
import { ThemeIcon } from "../../components/primitives/ThemeIcon.tsx";
import type { editorStateAction, resolveEditorIdentity } from "../documents/editor-identity.ts";
import { tipWithShortcut } from "../../shortcuts/display-binding-for.ts";
import { BrowseSegmented, type BrowseSegmentedOption } from "../../components/browse/BrowseSegmented.tsx";
import { DenButton } from "../../components/primitives/DenButton.tsx";
import { CheckIcon, CopyIcon, FindIcon, GotoLineIcon } from "../../components/source/viewer-icons.tsx";
import { formatSentenceCase } from "../../format/format-sentence-case.ts";
import { prettyCopyAction } from "./files-pretty-copy.ts";
import { FilesPathCrumbs } from "./FilesPathCrumbs.tsx";
import { formatWorkerCopyPath } from "../source/worker-workspaces.ts";
import { SOURCE_CONTENT_AVAILABILITY } from "../../api/vocab.generated.ts";

export function FilesEditorToolbar(props: { children: JSX.Element; actions: JSX.Element }) {
  return <div class="den-files-toolbar">
    {props.children}
    <span class="den-files-editor__toolbar-actions">{props.actions}</span>
  </div>;
}

type StatusChip = { label: string; onOpen?: () => void; ref?: (element: HTMLButtonElement) => void };
const LINE_LAYOUTS: BrowseSegmentedOption[] = [
  { id: "off", label: "Off", testId: "files-editor-layout-off" },
  { id: "wrap", label: "Wrap", testId: "files-editor-layout-wrap" },
  { id: "pretty", label: "Pretty", testId: "files-editor-layout-pretty" },
];

export type FilesEditorStatusProps = {
  identity: ReturnType<typeof resolveEditorIdentity>;
  windows?: JSX.Element;
  notices?: JSX.Element;
  dirtyCount: number;
  cursor?: { line: number; col: number };
  language: string;
  indent?: StatusChip;
  eol?: StatusChip;
  details?: JSX.Element;
  simplified?: boolean;
};

function StatusChipView(props: { chip: StatusChip; testId: string; class?: string }) {
  return <Show when={props.chip.onOpen} fallback={<span class="den-files-editor__status-detail" data-testid={props.testId}>{props.chip.label}</span>}>
    <button type="button" ref={element=>props.chip.ref?.(element)} class={`den-files-editor__status-toggle den-inset-icon-btn ${props.class ?? ""}`} data-testid={props.testId}
      aria-haspopup="menu" onClick={()=>props.chip.onOpen?.()}>{props.chip.label}</button>
  </Show>;
}

export function FilesEditorStatus(props: FilesEditorStatusProps) {
  return <div class="den-files-editor__status" data-files-ctx="no-menu" data-editor-identity={props.identity.id}>
    {props.windows}
    <Show when={props.identity.id !== "editing"}><span class={["den-files-editor__mode", {"den-files-editor__mode--readonly":props.identity.readOnly}]}
      data-testid="files-editor-mode" data-editor-identity={props.identity.id} aria-live="polite">
      <ThemeIcon slot={props.identity.icon} size={13} />{props.identity.label}
    </span></Show>
    {props.notices}
    <Show when={props.dirtyCount>0}><span data-testid="files-editor-unsaved-count">{props.dirtyCount} unsaved</span></Show>
    <Show when={props.cursor}>{cursor=><span>Ln {cursor().line}, Col {cursor().col}</span>}</Show>
    <span class="den-files-editor__status-language">{props.language}</span>
    <ShowLatest when={props.indent}>{chip=><StatusChipView chip={chip()} testId="files-editor-indent-chip" class="den-files-editor__status-indent" />}</ShowLatest>
    <ShowLatest when={props.eol}>{chip=><StatusChipView chip={chip()} testId="files-editor-eol-chip" />}</ShowLatest>
    {props.details}
    <Show when={props.simplified}><span class="den-files-editor__status-detail" data-testid="files-editor-simplified-chip">Simplified</span></Show>
    <span class="den-files-editor__status-spacer" />
    <LineLayoutControl />
  </div>;
}

/** Off, Wrap or Pretty for every Files reader; the choice is one saved setting. */
export function LineLayoutControl() {
  return <BrowseSegmented class="den-files-editor__layout" testId="files-editor-line-layout" ariaLabel="Line layout"
    options={LINE_LAYOUTS} value={editorLineLayoutPref()}
    onChange={(id) => {
      if (id === "off" || id === "wrap" || id === "pretty") void saveEditorLineLayout(id);
    }} />;
}

const FILES_COPY_CONTENTS_FAILURE = {
  code: "files_copy_contents_failed",
  title: "Couldn’t copy file contents",
  suggestedAction: "Wait for the file to load or try copying again.",
};

/** Copies a worker's formatted path or a project file's absolute path. */
export function copyPathForBuffer(
  buffer: Pick<FileBuffer, "rootId" | "path" | "workspaceKey" | "workerLabel" | "workerDisplayPrefix">,
  roots: readonly Pick<ProjectRoot, "id" | "path">[],
): string | undefined {
  if (buffer.workspaceKey) {
    return formatWorkerCopyPath(
      buffer.workerLabel?.trim() || "Worker",
      buffer.workerDisplayPrefix,
      buffer.path,
    );
  }
  const root = roots.find((r) => r.id === buffer.rootId);
  return root ? absolutePathForBuffer(root.path, buffer.path) : undefined;
}

/** The toolbar's find, go-to and copy menus, their buttons' command bar disclosures, and path copy. */
export function createEditorToolbarMenus(options: {
  projectId?: () => string;
  setToolbarMenu: (menu: { kind: FilesEditorToolbarMenuKind; anchor: ContextMenuAnchor }) => void;
  roots: () => readonly ProjectRoot[];
  buffer: () => FileBuffer;
  activeReaderHandle: () => SourceReaderHandle | undefined;
  activeEditorView: () => EditorView | undefined;
}) {
  let copiedTimer: ReturnType<typeof setTimeout> | undefined;
  let disposed = false;
  const [copiedPath, setCopiedPath] = createSignal(false);
  const resolvedCopyPath = (): string | undefined => copyPathForBuffer(options.buffer(), options.roots());
  const flashCopied = () => {
    if (disposed) return;
    setCopiedPath(true);
    if (copiedTimer) clearTimeout(copiedTimer);
    copiedTimer = setTimeout(() => setCopiedPath(false), 1400);
  };
  const copyAndFlash = (text: string) => {
    void writeClipboardText(text).then(flashCopied, () => undefined);
  };
  const onCopy = () => {
    const path = resolvedCopyPath();
    if (!path) return;
    copyAndFlash(path);
  };
  const onCopyRelative = () => {
    copyAndFlash(options.buffer().path);
  };
  const onCopyFileName = () => {
    copyAndFlash(options.buffer().name);
  };
  const reportCopyFailure = (cause: unknown) => {
    const projectId = options.projectId?.();
    if (projectId) reportSurfaceFailure(FILES_COPY_CONTENTS_FAILURE, cause, projectId);
  };
  const onCopyContents = () => {
    const reader = options.activeReaderHandle();
    if (reader) {
      void reader.content()
        .then(text => writeClipboardText(text))
        .then(() => flashCopied())
        .catch(reportCopyFailure);
      return;
    }
    const text =
      options.activeEditorView()?.state.doc.toString() ??
      filesBufferText(options.buffer());
    void writeClipboardText(text)
      .then(() => flashCopied())
      .catch(reportCopyFailure);
  };
  const copyMenuItems = (): ContextMenuItem[] => {
    const buffer = options.buffer();
    const view = options.activeEditorView();
    return copyPathMenuItems({
      copyAsShown: options.activeReaderHandle() || view?.dom.closest("[inert]") ? undefined : prettyCopyAction(view?.state, "document"),
      copyAbsolute: resolvedCopyPath() ? onCopy : null,
      copyRelative: onCopyRelative,
      copyFileName: onCopyFileName,
      copyContents: buffer.kind === "text" && (!buffer.deleted || buffer.deleted.previous.availability === SOURCE_CONTENT_AVAILABILITY.AVAILABLE) ? onCopyContents : null,
      absoluteTestId: "files-editor-copy-path",
      relativeTestId: "files-editor-copy-relative-path",
      fileNameTestId: "files-editor-copy-file-name",
      contentsTestId: "files-editor-copy-contents",
    });
  };
  onCleanup(() => {
    disposed = true;
    if (copiedTimer) clearTimeout(copiedTimer);
  });
  const openToolbarMenu = (kind: FilesEditorToolbarMenuKind, anchor: ContextMenuAnchor) => options.setToolbarMenu({ kind, anchor });
  const findMenuBind = bindChromeContextMenu((anchor) => openToolbarMenu("find", anchor));
  const gotoMenuBind = bindChromeContextMenu((anchor) => openToolbarMenu("goto", anchor));
  const copyMenuBind = bindChromeContextMenu((anchor) => openToolbarMenu("copy", anchor));

  const toolbarMenuItems = (kind: FilesEditorToolbarMenuKind): ContextMenuItem[] => {
    switch (kind) {
      case "find":
        return filesEditorFindMenuItems({
          findInFile: () => {
            const active = options.activeEditorView();
            if (active) openEditorFind(active);
            else { options.activeReaderHandle()?.focus(); openFind(); }
          },
          replaceInFile: options.buffer().workspaceKey
            ? undefined
            : () => {
                const active = options.activeEditorView();
                if (active) openEditorReplace(active);
              },
          findNext: () => invokeCommand("find.next"),
          findPrev: () => invokeCommand("find.prev"),
          selectAllMatches: () => invokeCommand("find.selectAllMatches"),
          findEverywhere: () => invokeCommand("find.everywhere"),
        });
      case "goto":
        return filesEditorGotoMenuItems({
          goToLine: () => {
            const active = options.activeEditorView();
            if (active) openEditorGotoLine(active);
            else void options.activeReaderHandle()?.gotoLine();
          },
          goToDefinition: () => invokeCommand("files.goToDefinition"),
          nextFinding: () => invokeCommand("editor.nextFinding"),
          previousFinding: () => invokeCommand("editor.previousFinding"),
          showSecretScreen: () => invokeCommand("files.showSecretScreen"),
        });
      case "copy":
        return copyMenuItems();
    }
  };

  return { copiedPath, onCopy, findMenuBind, gotoMenuBind, copyMenuBind, toolbarMenuItems, findBarDisclosure, gotoLineBarDisclosure };
}

export function FilesEditorHeaderChrome(props: {
  buffer: FileBuffer;
  versionAvailability: string | undefined;
  versionPicker: JSX.Element;
  stateAction: ReturnType<typeof editorStateAction>;
  stateActionBusy: boolean | undefined;
  stateActionDisabledReason: string | null;
  onRunStateAction: () => void;
  savedNotice: (checkIcon: JSX.Element) => JSX.Element;
  editable: boolean;
  saving: boolean;
  conflict: boolean;
  onDiscard: () => void;
  onSave: () => void;
  isMarkdown: boolean;
  historicalActive: boolean;
  mdView: "code" | "preview";
  onChangeMdView: (next: "code" | "preview") => void;
  previewActive: boolean;
  activeEditorView: () => EditorView | undefined;
  activeReaderHandle: () => SourceReaderHandle | undefined;
  toolbarMenus: ReturnType<typeof createEditorToolbarMenus>;
  onRevealSegment: (rootId: string, path: string, isDir: boolean) => void;
  symbolMenuOpen: boolean;
  onToggleSymbolMenu: (trigger: HTMLElement) => void;
  enclosingCrumbSymbol: {
    name: string;
    kind: string;
    startLine: number;
    endLine: number;
  } | null;
  onRenameSymbol: ((name: string) => void) | undefined;
}) {
  return (
    <FilesEditorToolbar
      actions={
        <>
          {props.versionPicker}
          <Show when={props.stateAction} keyed>
            {(action) => (
              <DenButton
                variant={
                  action.id === "restore-version" && props.versionAvailability === "absent"
                    ? "danger"
                    : "primary"
                }
                compact
                class="den-files-editor__state-action"
                data-testid={`files-editor-${action.id}`}
                data-state-action={action.id}
                disabled={props.stateActionDisabledReason != null}
                aria-label={
                  props.stateActionBusy ? `${action.label} in progress` : action.label
                }
                data-tip={props.stateActionDisabledReason ?? action.tip}
                data-tip-pos="below"
                onClick={props.onRunStateAction}
              >
                <ThemeIcon slot={action.icon} size={14} />
              </DenButton>
            )}
          </Show>
          {props.savedNotice(<CheckIcon size={13} />)}
          <Show when={props.editable && props.buffer.dirty}>
            <DenButton
              variant="ghost"
              compact
              data-testid="files-editor-discard"
              disabled={props.saving}
              onClick={() => props.onDiscard()}
            >
              Discard
            </DenButton>
            <DenButton
              variant="primary"
              compact
              data-testid="files-editor-save"
              data-tip={props.buffer.checkoutUnavailable ? "Checkout is no longer available on disk" : tipWithShortcut("Save", "files.save")}
              data-tip-pos="below"
              disabled={props.saving || props.conflict || props.buffer.checkoutUnavailable === true}
              onClick={() => props.onSave()}
            >
              {props.saving ? "Saving…" : "Save"}
            </DenButton>
          </Show>
          <Show when={props.isMarkdown && !props.historicalActive}>
            <BrowseSegmented
              class="den-files-editor__seg"
              testId="files-editor-md-toggle"
              ariaLabel="Markdown view"
              value={props.mdView}
              onChange={(id) => {
                if (id === "preview" || id === "code") {
                  props.onChangeMdView(id);
                }
              }}
              options={[
                { id: "code", label: "Code", testId: "files-editor-md-code" },
                {
                  id: "preview",
                  label: "Preview",
                  testId: "files-editor-md-preview",
                },
              ]}
            />
          </Show>
          <button
            type="button"
            class="den-files-editor__tool den-inset-icon-btn"
            data-testid="files-editor-find"
            data-tip={tipWithShortcut("Find", "find.inView")}
            data-tip-pos="below"
            aria-label="Find in file"
            aria-expanded={props.toolbarMenus.findBarDisclosure().expanded ? "true" : "false"}
            aria-controls={props.toolbarMenus.findBarDisclosure().controls}
            disabled={
              props.buffer.loading ||
              props.previewActive ||
              (!props.activeEditorView() && !props.activeReaderHandle())
            }
            onClick={() => {
              const active = props.activeEditorView();
              if (active) openEditorFind(active);
              else {
                props.activeReaderHandle()?.focus();
                openFind();
              }
            }}
            onContextMenu={props.toolbarMenus.findMenuBind.onContextMenu}
            onKeyDown={props.toolbarMenus.findMenuBind.onKeyDown}
          >
            <FindIcon />
          </button>
          <button
            type="button"
            class="den-files-editor__tool den-inset-icon-btn"
            data-testid="files-editor-goto"
            data-tip={tipWithShortcut("Go to line", "editor.goToLine")}
            data-tip-pos="below"
            aria-label="Go to line"
            aria-expanded={props.toolbarMenus.gotoLineBarDisclosure().expanded ? "true" : "false"}
            aria-controls={props.toolbarMenus.gotoLineBarDisclosure().controls}
            disabled={
              props.buffer.loading ||
              props.previewActive ||
              (!props.activeEditorView() && !props.activeReaderHandle())
            }
            onClick={() => {
              const active = props.activeEditorView();
              if (active) openEditorGotoLine(active);
              else void props.activeReaderHandle()?.gotoLine();
            }}
            onContextMenu={props.toolbarMenus.gotoMenuBind.onContextMenu}
            onKeyDown={props.toolbarMenus.gotoMenuBind.onKeyDown}
          >
            <GotoLineIcon />
          </button>
          <button
            type="button"
            class={["den-files-editor__tool den-inset-icon-btn", { "den-files-editor__tool--ok": props.toolbarMenus.copiedPath() }]}
            data-testid="files-editor-copy"
            data-tip-pos="below"
            aria-label="Copy path"
            onClick={props.toolbarMenus.onCopy}
            onContextMenu={props.toolbarMenus.copyMenuBind.onContextMenu}
            onKeyDown={props.toolbarMenus.copyMenuBind.onKeyDown}
          >
            <Show when={props.toolbarMenus.copiedPath()} fallback={<CopyIcon />}>
              <CheckIcon />
            </Show>
          </button>
        </>
      }
    >
      <FilesPathCrumbs
        rootId={props.buffer.rootId}
        rootLabel={props.buffer.rootLabel}
        path={props.buffer.path}
        workerLabel={props.buffer.workspaceKey ? (props.buffer.workerLabel?.trim() || "Worker") : undefined}
        testId="files-editor-crumb"
        onRevealSegment={props.onRevealSegment}
        fileSegment={(seg) => (
          <button
            type="button"
            class="den-files-editor__crumb-seg den-files-editor__crumb-file"
            data-files-ctx="breadcrumb"
            data-root={props.buffer.rootId}
            data-path={seg.path}
            data-isdir="false"
            aria-expanded={props.symbolMenuOpen ? "true" : "false"}
            aria-haspopup="listbox"
            onClick={(e) => props.onToggleSymbolMenu(e.currentTarget)}
          >
            {seg.name}
          </button>
        )}
      >
        <Show when={props.enclosingCrumbSymbol}>
          {(sym) => (
            <>
              <span class="den-files-editor__crumb-sep" aria-hidden="true">
                ›
              </span>
              <button
                type="button"
                class="den-files-editor__crumb-seg den-files-editor__crumb-symbol"
                data-testid="files-crumb-symbol-seg"
                data-tip={`Lines ${sym().startLine}–${sym().endLine} · right-click to rename`}
                aria-expanded={props.symbolMenuOpen ? "true" : "false"}
                aria-haspopup="listbox"
                onClick={(e) => props.onToggleSymbolMenu(e.currentTarget)}
                onContextMenu={(e) => {
                  e.preventDefault();
                  e.stopPropagation();
                  props.onRenameSymbol?.(sym().name);
                }}
              >
                <Show when={sym().kind}>
                  <span class="den-files-editor__crumb-symbol-kind">
                    {formatSentenceCase(sym().kind)}
                  </span>
                </Show>
                {sym().name}
              </button>
            </>
          )}
        </Show>
      </FilesPathCrumbs>
    </FilesEditorToolbar>
  );
}
