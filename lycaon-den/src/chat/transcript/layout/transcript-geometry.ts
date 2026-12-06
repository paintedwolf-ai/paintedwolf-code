import { createEffect, createMemo, createSignal, onCleanup, untrack } from "solid-js";
import { observeSharedContentBox } from "../../../layout/shared-resize-observer.ts";
import { fontSelection } from "../../../settings/appearance/font-prefs.ts";
import { effectiveTextScale } from "../../../platform/desktop/accessibility-text-size.ts";
import { onShellLayoutSettled } from "../../../shell/shell-layout-busy.ts";
import { TRANSCRIPT_DISCLOSURE_LAYOUT_EVENT } from "../presentation/transcript-disclosure.tsx";
import { observeTranscriptRowMutations } from "./transcript-row-mutations.ts";
import { transcriptLayoutRevision } from "./transcript-layout-revision.ts";
import { publishTranscriptRootRemPx, transcriptGeometryKey, transcriptInteriorSignature, transcriptSpacing, type TranscriptTypography } from "./transcript-spacing.ts";
import type { TranscriptRowMetrics } from "./transcript-row-content-estimate.ts";
import type { MeasuredTranscriptVirtualizer } from "./transcript-virtualizer.ts";

/** Coordinates column metrics, row observations, and explicit layout invalidations. */
export function createTranscriptGeometry(opts: {
  root: () => HTMLElement | null | undefined;
  enabled: () => boolean;
  viewport: () => HTMLElement | null;
}) {
  let measuredOrigin = 0;
  const [publishedOrigin, publishOrigin] = createSignal(measuredOrigin);
  const origin = () => {
    void publishedOrigin();
    return measuredOrigin;
  };
  const measureOrigin = () => {
    const [root, viewport, enabled] = untrack(() => [opts.root(), opts.viewport(), opts.enabled()] as const, false);
    if (!root?.isConnected || !viewport?.isConnected || !enabled) return;
    measuredOrigin = root.getBoundingClientRect().top - viewport.getBoundingClientRect().top + viewport.scrollTop;
    publishOrigin(measuredOrigin);
  };
  let virtualizer: MeasuredTranscriptVirtualizer | undefined;
  const [column, setColumn] = createSignal<{
    dimensions: Omit<TranscriptRowMetrics, "spacing">;
    typography: TranscriptTypography;
  } | null>(null);
  const interior = createMemo(() => transcriptInteriorSignature(transcriptSpacing()));
  const metrics = createMemo<TranscriptRowMetrics | null>(() => {
    interior();
    const size = column()?.dimensions;
    return size ? { ...size, spacing: untrack(transcriptSpacing) } : null;
  });
  const key = createMemo(() => {
    const size = metrics();
    const measured = column();
    return size && measured ? transcriptGeometryKey(size, interior(), measured.typography) : undefined;
  });
  const republish = () => untrack(() => virtualizer?.remeasureMounted(), false);

  let scheduleActiveSample: (() => void) | undefined;
  createEffect(() => opts.enabled() ? opts.root() : undefined, (root) => {
    if (!root) return;
    let disposed = false;
    let width = 0;
    let samplePending = false;
    const sample = () => {
      samplePending = false;
      if (disposed || width <= 0) return;
      measureOrigin();
      const remPx = Number.parseFloat(getComputedStyle(document.documentElement).fontSize) || 16;
      const bodyPx = Number.parseFloat(getComputedStyle(root).fontSize) || remPx;
      // Seams are rem in CSS and px in virtual geometry; one sample feeds both.
      publishTranscriptRootRemPx(remPx);
      const typography = untrack(() => ({
        uiFont: fontSelection("ui"),
        monoFont: fontSelection("mono"),
        scale: effectiveTextScale(),
        revision: transcriptLayoutRevision(),
      }), false);
      const previous = untrack(column, false);
      if (previous?.dimensions.widthPx === width && previous.dimensions.remPx === remPx && previous.dimensions.bodyPx === bodyPx &&
          previous.typography.uiFont === typography.uiFont && previous.typography.monoFont === typography.monoFont &&
          previous.typography.scale === typography.scale && previous.typography.revision === typography.revision) return;
      // Publish identity and measured metrics together after the stylesheet update.
      setColumn({ dimensions: { widthPx: width, remPx, bodyPx }, typography });
    };
    const scheduleSample = () => {
      if (samplePending) return;
      samplePending = true;
      queueMicrotask(sample);
    };
    const stop = observeSharedContentBox(root, (box) => {
      if (box.width <= 0 || width === box.width) return;
      width = box.width;
      // The delivered width belongs to the current layout, before paint.
      sample();
    });
    scheduleActiveSample = scheduleSample;
    const fontsReady = () => { scheduleSample(); republish(); };
    document.fonts?.addEventListener("loadingdone", fontsReady);
    const stopSettled = onShellLayoutSettled(fontsReady);
    const stopMutations = observeTranscriptRowMutations(root, (rows) => {
      for (const row of rows) virtualizer?.queueMeasurement(row);
    });
    const disclosure = (event: Event) => {
      const target = event.target;
      if (!(target instanceof Element)) return;
      const row = target.closest<HTMLElement>(".transcript-viewport-row[data-index]");
      if (row && root.contains(row)) virtualizer?.queueMeasurement(row);
    };
    root.addEventListener(TRANSCRIPT_DISCLOSURE_LAYOUT_EVENT, disclosure, true);
    return () => {
      disposed = true;
      scheduleActiveSample = undefined;
      stop();
      stopSettled();
      stopMutations();
      document.fonts?.removeEventListener("loadingdone", fontsReady);
      root.removeEventListener(TRANSCRIPT_DISCLOSURE_LAYOUT_EVENT, disclosure, true);
    };
  });
  createEffect(
    () => [fontSelection("ui"), fontSelection("mono"), effectiveTextScale(), transcriptLayoutRevision()],
    () => scheduleActiveSample?.(),
  );
  createEffect(key, republish);
  return {
    metrics,
    key,
    origin,
    measureOrigin,
    attach: (value: MeasuredTranscriptVirtualizer) => { virtualizer = value; },
    rowRef: (index: () => number) => {
      const [node, setNode] = createSignal<HTMLElement | undefined>(undefined, { ownedWrite: true });
      const rowIndex = createMemo(index);
      let bound: HTMLElement | undefined;
      createEffect(
        () => [node(), rowIndex()] as const,
        ([element, next]) => {
          if (!element) return;
          element.setAttribute("data-index", String(next));
          // The queued sample takes a geometry snapshot; only this row binding watches its index.
          if (next >= 0) untrack(() => virtualizer?.queueMeasurement(element), false);
        },
      );
      onCleanup(() => { if (bound) virtualizer?.forgetMeasurement(bound); });
      return (element: HTMLElement) => {
        if (bound && bound !== element) virtualizer?.forgetMeasurement(bound);
        bound = element;
        setNode(element);
      };
    },
  };
}
