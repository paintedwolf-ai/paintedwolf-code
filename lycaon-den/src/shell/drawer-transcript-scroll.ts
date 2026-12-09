import { scrollportMotionContaining } from "../platform/scrolling/scrollport-motion.ts";

const SECTION_SUMMARY = ".den-worker-transcript-section-summary";
const SECTION_BODY = ".den-worker-transcript-section-body";
const SECTION = ".den-worker-transcript-section";

/** Height of the pinned title stack above an entry: its own section's title and every one above it. */
function drawerPinnedClearance(entry: Element): number {
  const section = entry.closest(SECTION);
  const summary = section?.querySelector<HTMLElement>(`:scope > ${SECTION_SUMMARY}`);
  if (!summary) return 0;
  const top = Number.parseFloat(getComputedStyle(summary).top);
  return (Number.isFinite(top) ? top : 0) + summary.offsetHeight;
}

/**
 * Scrolls a section entry to the top of the reading area, below the pinned titles.
 * A section itself lays out no box, so its body stands in for it. Undefined when
 * the entry is not inside a scrollport.
 */
export function revealDrawerTranscriptEntry(entry: HTMLElement): Promise<boolean> | undefined {
  const target = entry.matches(SECTION)
    ? entry.querySelector<HTMLElement>(`:scope > ${SECTION_BODY}`) ?? entry
    : entry;
  const motion = scrollportMotionContaining(target);
  const scroller = motion?.viewport;
  if (!motion || !scroller) return undefined;
  const top =
    target.getBoundingClientRect().top -
    scroller.getBoundingClientRect().top +
    scroller.scrollTop;
  return motion.revealOffset(Math.max(0, top - drawerPinnedClearance(target)));
}

/** Scrolls a pane's section so its body starts just below the titles pinned above it. */
export function pinDrawerTranscriptSection(pane: HTMLElement | undefined, sectionKey: string): Promise<boolean> {
  const section = pane?.querySelector<HTMLElement>(`:scope > ${SECTION}[data-section="${sectionKey}"]`);
  return (section && revealDrawerTranscriptEntry(section)) || Promise.resolve(false);
}
