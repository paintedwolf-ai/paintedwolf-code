import { isWorkerFileBuffer } from "../documents/project-files-buffer-kind.ts";
import type { FindingDiagnosticHandlers } from "../../components/source/annotations/findings-diagnostics.ts";
import type { FindingLineMark } from "../../components/source/annotations/knowing-gutter-model.ts";
import type { AttributionMark } from "../../components/source/annotations/knowing-gutter-model.ts";
import { createEffect, untrack } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { FilesEditorScope } from "../components/files-scope.ts";
import type { SecurityFinding, SourceAttributionResponse } from "../../api/types.ts";
import { setFindingDiagnostics } from "../../components/source/annotations/findings-diagnostics.ts";
import { findingsByLine, mergeAttributionIntervals } from "../../components/source/annotations/knowing-gutter-model.ts";
import { setLineGutterAttribution, setLineGutterFindings } from "../../components/source/annotations/line-gutter.ts";
import { applyEditorScopeDiff, type ScopeComparisonCheckout } from "../../components/source/diff/scope-diff.ts";
import { loadEditorAnnotations } from "./editor-annotations.ts";
import { clearFilesEditorFindings, setFilesEditorFindings } from "./files-editor-findings.ts";
import { tipSha } from "../review/review-model.ts";
import {
  resolvedScope,
  scopeBaseline,
  scopeChangeKindFor,
  scopeComparisonTarget,
  scopeEffectFor,
  scopeSessionId,
} from "../tree/scope-resolution.ts";
import {
  bufferCheckoutWorktreeId,
  singleCheckoutWorktreeId,
  workspaceRootCheckout,
} from "../source/files-checkout-scope.ts";
import { comparisonEndpoints } from "../source/source-comparison.ts";
import type { EditorView } from "@codemirror/view";
import type { CodeScanEvent } from "../../api/types.ts";
import { SOURCE_CONTENT_AVAILABILITY } from "../../api/vocab.generated.ts";

type EditorComparisonOptions = FilesEditorScope & {
  editorScopeRevision: () => string;
  dropCondenseRequest: () => void;
  condenseIfRequested: (view: EditorView) => void;
};

export function observeEditorComparison(options: EditorComparisonOptions) {
  const { projectId: currentProjectId, sessionId: currentSessionId, client: currentClient, buffer, live, chromeReady,
    historicalActive, editorView, editorScopeRevision, dropCondenseRequest, condenseIfRequested } = options;
  const binding = { get view() { return options.currentView(); } };
  let presentedRange: { fileId: string; afterOrdinal: number } | null = null;
  let comparisonRequest: { client: LycaonClient; key: string; result: Promise<import("../../api/types.ts").SourceComparison> } | undefined;
  let displayedComparisonRevision: string | undefined;
  let displayedComparisonSHA: string | undefined;
  // Another window may acknowledge this file while this view is still reading.
  createEffect(() => {
    const view = editorView();
    if (!live()) return { kind: "idle" as const, view };
    const comparisonRevision = editorScopeRevision();
    const client = currentClient();
    const file = buffer();
    const { path, rootId } = file;
    const sha = (file.baseSha256 ?? "").trim();
    if (!path || !rootId || file.kind !== "text" || isWorkerFileBuffer(file) || historicalActive()) {
      return { kind: "clear" as const, view };
    }
    const projectId = currentProjectId();
    const changeKind = scopeChangeKindFor(projectId, rootId, path);
    if (changeKind === "deleted" || file.deleted != null || file.loadError != null) {
      return { kind: "clear" as const, view };
    }
    if (!chromeReady() || !view) return { kind: "wait" as const, view };
    const reviewRoot = resolvedScope(projectId).reviewRoots?.find((root) => root.id === rootId);
    return {
      kind: "read" as const, view, fileId: file.fileId, rootId, path, projectId, client, changeKind, sha, comparisonRevision,
      change: scopeEffectFor(projectId, rootId, path), baseline: scopeBaseline(projectId),
      target: scopeComparisonTarget(projectId, rootId, path),
      sessionId: scopeSessionId(projectId) ?? currentSessionId(),
      bufferCheckout: singleCheckoutWorktreeId(bufferCheckoutWorktreeId(projectId, file)),
      displayedRoot: workspaceRootCheckout(projectId, rootId),
      reviewRoot,
    };
  }, (scope) => {
    const clear = () => { if (scope.view) applyEditorScopeDiff(scope.view, null); };
    const dropCondense = () => untrack(dropCondenseRequest);
    if (scope.kind === "idle") {
      presentedRange = null;
      comparisonRequest = undefined;
      displayedComparisonRevision = undefined;
      displayedComparisonSHA = undefined;
      clear();
      return;
    }
    if (scope.kind === "clear") {
      presentedRange = null;
      clear();
      dropCondense();
      return;
    }
    if (scope.kind === "wait") return;
    const {
      fileId, rootId, path, projectId, client, changeKind, sha, comparisonRevision,
      change, baseline, sessionId, bufferCheckout, displayedRoot, reviewRoot,
    } = scope;
    if (baseline !== "presentation" || (presentedRange && fileId && presentedRange.fileId !== fileId)) {
      presentedRange = null;
    }
    const held = presentedRange;
    if (!client || !baseline || (!change && !held) || !sha) {
      clear();
      dropCondense();
      return;
    }
    // Comparison marks map from saved text through unsaved edits.
    // Pending scope updates preserve the displayed comparison.
    if (change && sha !== tipSha(change.tip)) return;
    if (changeKind === "added" && !held) clear();
    const baseTarget = held && "fileId" in scope.target
      ? { ...scope.target, fileId: held.fileId, presentationAfterOrdinal: held.afterOrdinal }
      : scope.target;
    const reviewCheckout = reviewRoot?.checkout?.trim() || undefined;
    if (bufferCheckout === null) {
      clear();
      dropCondense();
      return;
    }
    let target = baseTarget;
    let requestWorktreeId: string | undefined;
    let checkout: ScopeComparisonCheckout;
    if ("path" in baseTarget && baseTarget.baseline === "commit") {
      if (bufferCheckout) {
        requestWorktreeId = bufferCheckout;
        if (reviewCheckout !== bufferCheckout) {
          target = { rootId, path, baseline: "commit" };
        }
        checkout = { kind: "worktree", worktreeId: bufferCheckout };
      } else if (displayedRoot && !displayedRoot.worktreeId && !displayedRoot.branchId && displayedRoot.path) {
        checkout = displayedRoot.repoId
          ? { kind: "main-checkout", rootId, repoId: displayedRoot.repoId, path: displayedRoot.path }
          : { kind: "plain-folder", rootId, path: displayedRoot.path };
      } else {
        checkout = { kind: "unknown" };
      }
    } else {
      if (reviewCheckout && bufferCheckout && bufferCheckout !== reviewCheckout) {
        clear();
        dropCondense();
        return;
      }
      if (reviewCheckout) {
        checkout = { kind: "worktree", worktreeId: reviewCheckout, sessionId, rootPath: reviewRoot?.path };
      } else if (reviewRoot && !reviewRoot.checkout && !reviewRoot.branchId && reviewRoot.path) {
        if (bufferCheckout) {
          clear();
          dropCondense();
          return;
        }
        checkout = reviewRoot.repoId
          ? { kind: "main-checkout", rootId, repoId: reviewRoot.repoId, path: reviewRoot.path, sessionId }
          : { kind: "plain-folder", rootId, path: reviewRoot.path, sessionId };
      } else {
        checkout = { kind: "unknown" };
      }
    }
    const requestKey = JSON.stringify([
      projectId,
      sessionId,
      requestWorktreeId ?? "",
      displayedRoot?.path ?? "",
      reviewRoot?.path ?? "",
      target,
      sha,
      comparisonRevision,
    ]);
    if (comparisonRequest?.key !== requestKey || comparisonRequest.client !== client) {
      comparisonRequest = {
        client,
        key: requestKey,
        result: client.getProjectSourceComparison(projectId, target, {
          sessionId,
          ...(requestWorktreeId ? { worktreeId: requestWorktreeId } : {}),
        }),
      };
    }
    let cancelled = false;
    const request = comparisonRequest;
    void request.result.then(
        (d) => {
          if (cancelled || !binding.view) return;
          const endpoints = comparisonEndpoints(d);
          if (!endpoints) {
            clear();
            dropCondense();
            return;
          }
          const { before, after } = endpoints;
          if (baseline === "presentation" && d.file_id && d.presentation_after_ordinal != null) {
            presentedRange = { fileId: d.file_id, afterOrdinal: d.presentation_after_ordinal };
          }
          if (before.availability !== SOURCE_CONTENT_AVAILABILITY.AVAILABLE) {
            clear();
            dropCondense();
            return;
          }
          // A changed disk revision requires a fresh comparison.
          const head = after.sha256?.trim() || (change ? tipSha(change.tip) : "") || "";
          if (head !== (buffer().baseSha256 ?? "").trim()) return;
          applyEditorScopeDiff(binding.view, {
            original: before.content ?? "",
            tip: after.availability === SOURCE_CONTENT_AVAILABILITY.AVAILABLE ? after.content ?? "" : null,
            attribution: d.attribution,
            checkout,
          });
          displayedComparisonRevision = comparisonRevision;
          displayedComparisonSHA = sha;
          condenseIfRequested(binding.view);
        },
        () => {
          if (comparisonRequest === request) comparisonRequest = undefined;
          if (!cancelled) {
            clear();
            dropCondense();
          }
        },
      );
    return () => { cancelled = true; };
  });

  // Review opens can reuse the displayed comparison.
  createEffect(() => {
    if (!buffer().condenseContext || !chromeReady() || displayedComparisonRevision !== editorScopeRevision() || displayedComparisonSHA !== buffer().baseSha256) return;
    return editorView();
  }, (view) => {
    if (view) untrack(() => condenseIfRequested(view));
  });

}

type EditorAnnotationsOptions = Omit<FilesEditorScope, "editorView"> & {
  scanUpdate: () => Pick<CodeScanEvent, "scan_id" | "status"> | undefined;
  setAttrMarks: (marks: AttributionMark[]) => unknown;
  setFindingMarks: (marks: FindingLineMark[]) => unknown;
  setFindingRecords: (findings: SecurityFinding[]) => unknown;
  setFindingsScanId: (id: string) => unknown;
  setFindingsTruncated: (truncated: boolean) => unknown;
  findingDiagnosticHandlers: FindingDiagnosticHandlers;
};

export function observeEditorAnnotations(options: EditorAnnotationsOptions) {
  const { projectId: currentProjectId, sessionId: currentSessionId, client: currentClient, buffer, live, chromeReady,
    historicalActive, scanUpdate, setAttrMarks, setFindingMarks, setFindingRecords,
    setFindingsScanId, setFindingsTruncated, findingDiagnosticHandlers } = options;
  const binding = { get view() { return options.currentView(); } };
  // Attribution follows lines in the active comparison.
  createEffect(() => {
    if (!live()) return;
    const client = currentClient();
    const projectId = currentProjectId();
    const sessionId = currentSessionId();
    const scan = scanUpdate();
    const file = buffer();
    return { client, projectId, sessionId, path: file.path, rootId: file.rootId, key: file.key,
      sha: (file.baseSha256 ?? "").trim(), eligible: chromeReady() && !!file.path && !!file.rootId
        && file.kind === "text" && !isWorkerFileBuffer(file) && !historicalActive(),
      scanId: scan?.scan_id, scanStatus: scan?.status };
  }, (scope) => {
    if (!scope) return;
    const { client, projectId, sessionId, path, rootId, sha, key, eligible } = scope;
    if (!eligible || !client) {
      setAttrMarks([]);
      setFindingMarks([]);
      setFindingRecords([]);
      setFindingsScanId("");
      setFindingsTruncated(false);
      clearFilesEditorFindings(key);
      if (binding.view) {
        setLineGutterAttribution(binding.view, []);
        setLineGutterFindings(binding.view, []);
        setFindingDiagnostics(binding.view, path, []);
      }
      return;
    }

    let cancelled = false;
    const applyHonest = (
      head: string,
      intervals: SourceAttributionResponse["intervals"],
      findings: SecurityFinding[],
      scanId: string,
      truncated: boolean,
    ) => {
      if (cancelled || untrack(() => buffer().dirty)) return;
      // Marks describe the saved text they were computed for.
      const honest = Boolean(sha) && head === sha;
      const nextAttr = honest ? mergeAttributionIntervals(intervals) : [];
      const nextFindings = honest ? findingsByLine(path, findings) : [];
      const nextRecords = honest ? findings : [];
      setAttrMarks(nextAttr);
      setFindingMarks(nextFindings);
      setFindingRecords(nextRecords);
      setFindingsScanId(scanId);
      setFindingsTruncated(honest && truncated);
      setFilesEditorFindings(key, nextFindings);
      if (binding.view) {
        setLineGutterAttribution(binding.view, nextAttr);
        setLineGutterFindings(binding.view, nextFindings);
        setFindingDiagnostics(
          binding.view,
          path,
          nextRecords,
          findingDiagnosticHandlers,
        );
      }
    };

    // Typing carries the marks already shown; a save or scan refreshes them.
    if (untrack(() => buffer().dirty)) return;
    if (!sha) {
      applyHonest("", [], [], "", false);
      return;
    }

    void loadEditorAnnotations(client, { projectId, rootId, path, sessionId }).then((result) => {
      if (cancelled) return;
      applyHonest(
        result.attribution.head_sha256 ?? "",
        result.attribution.intervals ?? [],
        result.findings,
        result.scanId,
        result.findingsTruncated,
      );
    });
    return () => { cancelled = true; };
  });

}
