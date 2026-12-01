import type { JSX } from "@solidjs/web";
import { createLayoutBandRef, LAYOUT_BAND_SCALES } from "../../layout/layout-bands.ts";
import { tipWithShortcut } from "../../shortcuts/display-binding-for.ts";
import { CopyIcon, FindIcon, GotoLineIcon } from "../../components/source/viewer-icons.tsx";
import { FilesEditorToolbar, FilesEditorStatus, type FilesEditorStatusProps } from "./FilesEditorChrome.tsx";
import { findBarDisclosure, gotoLineBarDisclosure } from "../../find/command-bar-disclosure.ts";
import { FilesPathCrumbs } from "./FilesPathCrumbs.tsx";

export function ReadonlyFilesDocument(props: {
  title: string;
  actions?: JSX.Element;
  onFind: () => void;
  onGotoLine: () => void;
  onCopy: () => void;
  status: FilesEditorStatusProps;
  children: JSX.Element;
}) {
  const editorBand = createLayoutBandRef(LAYOUT_BAND_SCALES.filesEditor);
  return <div class="den-files-editor" ref={editorBand}>
    <FilesEditorToolbar actions={<>
        {props.actions}
        <button type="button" class="den-files-editor__tool den-inset-icon-btn" data-testid="files-readonly-find" aria-label="Find in file" aria-expanded={findBarDisclosure().expanded ? "true" : "false"} aria-controls={findBarDisclosure().controls} data-tip={tipWithShortcut("Find", "find.inView")} data-tip-pos="below" onClick={() => props.onFind()}><FindIcon /></button>
        <button type="button" class="den-files-editor__tool den-inset-icon-btn" data-testid="files-readonly-goto" aria-label="Go to line" aria-expanded={gotoLineBarDisclosure().expanded ? "true" : "false"} aria-controls={gotoLineBarDisclosure().controls} data-tip={tipWithShortcut("Go to line", "editor.goToLine")} data-tip-pos="below" onClick={() => props.onGotoLine()}><GotoLineIcon /></button>
        <button type="button" class="den-files-editor__tool den-inset-icon-btn" data-testid="files-readonly-copy" aria-label="Copy contents" onClick={() => props.onCopy()}><CopyIcon /></button>
    </>}>
      <FilesPathCrumbs rootId="" rootLabel="" path="" onRevealSegment={() => {}}>
        <span class="den-files-editor__crumb-seg den-files-editor__crumb-file">{props.title}</span>
      </FilesPathCrumbs>
    </FilesEditorToolbar>
    <div class="den-files-editor__document-stage">{props.children}</div>
    <FilesEditorStatus {...props.status} />
  </div>;
}
