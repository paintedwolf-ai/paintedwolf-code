import { Show, createEffect, createMemo, createSignal, onCleanup, untrack } from "solid-js";
import { EditorView } from "@codemirror/view";
import { StateEffect } from "@codemirror/state";
import type { LycaonClient } from "../../api/client.ts";
import { chatContentDocumentKey, type ChatContentDocument } from "../../chat/transcript/content/chat-content-document.ts";
import type { ChatContentAccess, ChatContentMatch } from "../../chat/transcript/content/chat-content-reader.ts";
import { useChatPrettyReader } from "./chat-pretty-reader.ts";
import { inlineRange } from "../editor/chat-content-viewport.ts";
import { useChatContentAccess } from "../../chat/transcript/content/use-chat-content-access.ts";
import { bindChatContentFind } from "../../chat/transcript/content/chat-content-find.ts";
import { useChatProcessText } from "./chat-process-text.ts";
import { bindFindableView } from "../../find/use-findable-view.ts";
import { activateFindableViewForEditor, findController, openFind, setFindCaseSensitive, setFindQuery } from "../../find/find-controller.ts";
import { openGotoLine } from "../../find/goto-line-controller.ts";
import { editorDisplayPrefs } from "../../components/source/editor/editor-display-prefs.ts";
import { ChatContentEditor } from "../editor/chat-content-editor.ts";
import { createReadonlyTextEditor } from "../../components/source/reader/readonly-text-editor.ts";
import { ReadonlyFilesDocument } from "../editor/ReadonlyFilesDocument.tsx";
import { editorPrettyPref } from "../../settings/editor/editor-prefs.ts";
import type { PrettyConfig } from "../../components/source/pretty/pretty-rescan.ts";
import { copyTextToClipboard } from "../../utils/clipboard.ts";
import { projectFilesState } from "../documents/files-buffer-state.ts";
import { resolveEditorIdentity } from "../documents/editor-identity.ts";
import { indentChipLabel } from "../../components/source/editor/indent-detect.ts";
import { DocumentWindows } from "./DocumentWindows.tsx";
import { useResidentInteractive } from "../../ui/resident-presence-context.tsx";
import { reportSurfaceFailure } from "../../notices/surface-failure.ts";
import {
  buildRawRedactionExtension,
  type ChatRetainedText,
  extractInlineRedactionSpans,
  resolveChatContentLanguage,
  useChatContentLineWidth,
} from "./chat-content-pretty.ts";

const contentFailure = {
  code: "chat_content_unavailable",
  title: "Content unavailable",
  suggestedAction: "Reopen the content from the chat, or check the connection.",
};
const changingFailure = {
  code: "chat_content_changing",
  title: "Content is still changing",
  suggestedAction: "Try again when the command finishes.",
};
const copyFailure = {
  code: "chat_content_copy_failed",
  title: "Couldn’t copy the content",
  suggestedAction: "Check the connection and copy again.",
};

export function ChatContentPage(props: { projectId: string; document: ChatContentDocument; client: LycaonClient | null; onHandle?: (handle: {gotoLine: () => void} | undefined) => void }) {
  const interactive = useResidentInteractive();
  const [host, setHost] = createSignal<HTMLElement | null>(null);
  const [found, setFound] = createSignal<ChatContentMatch>();
  const copyAbort = new AbortController();
  onCleanup(() => copyAbort.abort());
  const reportError = (cause: unknown) => reportSurfaceFailure(contentFailure, cause, props.projectId);
  const reportCopyError = (cause: unknown) => reportSurfaceFailure(copyFailure, cause, props.projectId);
  const reportChanging = (cause: unknown) => reportSurfaceFailure(changingFailure, cause, props.projectId);
  const prettyEnabled = editorPrettyPref;
  const process = useChatProcessText(() => props.document, () => props.client, prettyEnabled, reportError);
  const access = useChatContentAccess(() => props.document, () => props.client, reportError);
  const [reader, setReader] = createSignal<ChatContentEditor>();
  const [inlineEditor, setInlineEditor] = createSignal<EditorView>();
  const pretty = useChatPrettyReader(() => props.document, access, prettyEnabled, reader, inlineEditor, reportChanging);
  const retainedText = pretty.snapshot;
  const [cursor, setCursor] = createSignal({ line: 1, col: 1 });
  const pagedContent = () => retainedText() ? undefined : access();
  const activeEditor = () => (pagedContent() ? reader()?.reader.view : inlineEditor());
  const statusListeners = new WeakSet<EditorView>();
  createEffect(activeEditor, (view) => {
    if (!view) return;
    const updateStatus = () => untrack(() => {
      if (view !== activeEditor()) return;
      const position = view.state.selection.main.head;
      const content = pagedContent() ? reader()?.reader.document.at(position) : undefined;
      const line = view.state.doc.lineAt(position);
      setCursor({ line: content ? content.slot.index + 1 : line.number, col: position - line.from + 1 });
    }, false);
    updateStatus();
    if (statusListeners.has(view)) return;
    statusListeners.add(view);
    view.dispatch({ effects: StateEffect.appendConfig.of(EditorView.updateListener.of(update => {
      if (update.selectionSet || update.docChanged) updateStatus();
    })) });
  });
  const revealInInlinePretty = (match: ChatContentMatch) => {
    const view = inlineEditor();
    if (!view) return;
    view.dispatch({ selection: inlineRange(view.state.doc, match), scrollIntoView: true });
  };
  const reveal = (match: ChatContentMatch) => {
    const editor = reader();
    if (editor && pagedContent()) void editor.revealMatch(match);
    else revealInInlinePretty(match);
  };
  let revealed: ChatContentDocument | undefined;
  createEffect(() => {
    const document = props.document;
    const offset = document.revealOffset;
    return offset === undefined || !activeEditor() ? undefined : { document, offset };
  }, (target) => {
    if (!target || target.document === revealed) return;
    revealed = target.document;
    untrack(() => reveal({ offset: target.offset, length: 0 }), false);
  });
  createEffect(() => ({ prefs: editorDisplayPrefs(), reader: reader() }), current => {
    if (current.reader) untrack(() => current.reader?.reader.prefs(current.prefs), false);
  });
  createEffect(() => [findController.isOpen(), findController.query()] as const, (_query, previous) => {
    if (!previous) return;
    setFound(undefined);
    untrack(reader, false)?.clearMatch();
  });
  createEffect(() => findController.isOpen() ? found() : undefined, (match) => {
    if (match !== undefined) untrack(() => reveal(match), false);
  });
  bindChatContentFind({ access: () => interactive() ? access() : undefined, host, collapsed: () => false, expand: () => () => {}, reveal: setFound, onError: reportChanging });
  bindFindableView({ id: untrack(() => chatContentDocumentKey(props.document), false), root: host,
    get provider() { return pagedContent() ? "dom" : "codemirror"; }, getEditorView: activeEditor, primary: interactive, enabled: interactive });
  createEffect(() => {
    const request = props.document.find, view = inlineEditor();
    return request && view && interactive() ? { request, view } : undefined;
  }, (current) => {
    if (!current) return;
    const { request, view } = current;
    let active = true;
    queueMicrotask(() => {
      if (!active || !findController.isOpen() || !activateFindableViewForEditor(view)) return;
      setFindCaseSensitive(request.caseSensitive);
      openFind();
      const targetOffset = request.offset !== undefined ? inlineRange(view.state.doc, { offset: request.offset, length: 0 }).anchor : 0;
      view.dispatch({ selection: { anchor: Math.max(0, Math.min(view.state.doc.length, targetOffset)) } });
      setFindQuery(request.query);
    });
    return () => { active = false; };
  });
  const gotoLine = () => {
    const editor = reader(), view = activeEditor(), content = access();
    if (!view) return;
    if (!pagedContent() || !editor || !content) { openGotoLine(view); return; }
    openGotoLine({ lineCount: Math.max(1, content.rows()),
      currentLine: (editor.reader.document.at(view.state.selection.main.head)?.slot.index ?? 0) + 1,
      focus: () => view.focus(), goTo: (line, column) => { void editor.revealRow(line - 1, column); },
    });
  };
  const copy = () => {
    const content = access();
    if ((props.document.content.kind === "retained" || props.document.content.kind === "command_receipts") && !content) {
      reportCopyError(new Error("Reconnect to copy the complete document."));
      return;
    }
    void (content ? content.copyAll(copyAbort.signal) : Promise.resolve(inlineEditor()?.state.doc.toString() ?? ""))
      .then(copyTextToClipboard).catch(reportCopyError);
  };
  createEffect(() => props.onHandle, (report) => {
    report?.({ gotoLine });
    if (report) return () => report(undefined);
  });
  const isProcessSnapshot = () => props.document.content.kind === "process" && prettyEnabled();
  // An unsettled receipt is a snapshot of records that are still being written.
  const isSnapshot = () => isProcessSnapshot() || access()?.settled() === false;
  const refreshSnapshot = () => {
    if (isProcessSnapshot()) process.refresh();
    else void access()?.refresh(copyAbort.signal).catch(reportError);
  };
  const resolvedLanguage = createMemo(() => resolveChatContentLanguage(props.document));
  const resolvedLineWidth = useChatContentLineWidth(() => props.client, () => props.projectId, () => props.document, () => resolvedLanguage().formatters);
  return <section ref={setHost} class="den-source-reader" data-testid="chat-content-page" aria-label={props.document.title}>
    <ReadonlyFilesDocument title={props.document.title}
      actions={<Show when={isSnapshot()}><button type="button" class="den-files-editor__tool den-inset-icon-btn" data-testid="chat-process-pretty-refresh" aria-label="Refresh snapshot" onClick={refreshSnapshot}>Refresh</button></Show>}
      onFind={() => { activeEditor()?.focus(); openFind(); }} onGotoLine={gotoLine} onCopy={copy}
      status={{ identity: resolveEditorIdentity({ historical: false, workerDraft: false, deleted: false, writable: null, preview: false, editable: false, unsupported: true }),
        windows: <DocumentWindows projectId={props.projectId} />,
        dirtyCount: projectFilesState(props.projectId).order.filter(key => projectFilesState(props.projectId).byKey[key]?.dirty).length,
        cursor: cursor(), language: resolvedLanguage().label, indent: { label: indentChipLabel(editorDisplayPrefs().indent) },
        details: <><Show when={isSnapshot()}><span class="den-files-editor__status-detail" data-testid="chat-process-pretty-snapshot">Snapshot</span></Show><span class="den-files-editor__status-detail" data-testid="files-editor-encoding-chip">UTF-8</span></>,
      }}>
    <Show keyed when={pagedContent()} fallback={<InlineChatContent document={props.document} prettyEnabled={prettyEnabled()} languageExtension={resolvedLanguage().extension} lineWidth={resolvedLineWidth()} processText={process.text()} retainedText={retainedText()} onEditor={setInlineEditor} restorePlace={pretty.restoreInline} />}>
      {content => <PagedChatContent access={content} createEditor={(host, content) => new ChatContentEditor(host, content, editorDisplayPrefs(), reportError, pretty.takePlace(content))} onEditor={setReader} />}
    </Show>
    </ReadonlyFilesDocument>
  </section>;
}

function PagedChatContent(props: {
  access: ChatContentAccess;
  createEditor: (host: HTMLElement, access: ChatContentAccess) => ChatContentEditor;
  onEditor: (editor: ChatContentEditor | undefined) => void;
}) {
  const [host, setHost] = createSignal<HTMLDivElement>();
  createEffect(() => {
    const element = host(), content = props.access;
    return element ? { element, content, revision: content.revision(), create: props.createEditor, report: props.onEditor } : undefined;
  }, (scope) => {
    if (!scope) return;
    const editor = untrack(() => scope.create(scope.element, scope.content), false);
    scope.report(editor);
    return () => { editor.destroy(); scope.report(undefined); };
  });
  return <div class="den-source-reader__editors"><div class="den-source-reader__editor" ref={setHost} /></div>;
}

function InlineChatContent(props: {
  document: ChatContentDocument;
  prettyEnabled: boolean;
  languageExtension: ReturnType<typeof resolveChatContentLanguage>["extension"];
  lineWidth: number | undefined;
  processText: string;
  retainedText?: ChatRetainedText;
  restorePlace: (editor: EditorView) => (() => void) | undefined;
  onEditor: (editor: EditorView | undefined) => void;
}) {
  const [parent, setParent] = createSignal<HTMLDivElement>();
  const rawText = () => {
    if (props.retainedText) return props.retainedText.text;
    const content = props.document.content;
    if (content.kind === "inline") return content.text;
    if (content.kind === "retained") return (content.reference.preview_rows ?? []).map(row => row.text).join("");
    return content.kind === "process" ? props.processText : "";
  };
  const redactionSpans = () => {
    if (props.retainedText) return props.retainedText.spans;
    const content = props.document.content;
    return content.kind === "inline" ? extractInlineRedactionSpans(content.redaction) : [];
  };
  const prettyConfig = (): PrettyConfig => ({
    enabled: props.prettyEnabled,
    ...(props.document.path ? { path: props.document.path } : {}),
    ...(props.document.language ? { languageHint: props.document.language } : {}),
    ...(props.lineWidth ? { lineWidth: props.lineWidth } : {}),
  });
  createReadonlyTextEditor({
    parent, surface: "diff-viewer", text: rawText, language: () => props.languageExtension, pretty: prettyConfig, commandBridge: true,
    marks: () => buildRawRedactionExtension(rawText(), redactionSpans()),
    onEditor: view => {
      const stopRestore = props.restorePlace(view);
      if (stopRestore) view.dispatch({ effects: StateEffect.appendConfig.of(
        EditorView.updateListener.of(update => { if (update.selectionSet) stopRestore(); }),
      ) });
      props.onEditor(view);
      return () => { stopRestore?.(); props.onEditor(undefined); };
    },
  });
  return <div class="den-source-reader__editors"><div class="den-source-reader__editor" ref={setParent} /></div>;
}
