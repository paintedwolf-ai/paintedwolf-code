import { scrollportMotionContaining } from "../platform/scrolling/scrollport-motion.ts";

const SECTION_SUMMARY = ".den-worker-transcript-section-summary";
const SECTION_BODY = ".den-worker-transcript-section-body";

function sectionHeaderHeight(pane: HTMLElement): number {
  return (
    pane.querySelector<HTMLElement>(SECTION_SUMMARY)?.offsetHeight ?? 32
  );
}

export function pinDrawerTranscriptSection(args: {
  pane: HTMLElement | undefined;
  sectionKey: string;
  sectionIndex: number;
}): Promise<boolean> {
  const pane = args.pane;
  if (!pane || args.sectionIndex < 0) return Promise.resolve(false);
  const motion = scrollportMotionContaining(pane);
  const scroller = motion?.viewport;
  const body = pane.querySelector<HTMLElement>(
    `[data-section="${args.sectionKey}"] ${SECTION_BODY}`,
  );
  if (!scroller || !body) return Promise.resolve(false);
  const header = sectionHeaderHeight(pane);
  const bodyTop =
    body.getBoundingClientRect().top -
    scroller.getBoundingClientRect().top +
    scroller.scrollTop;
  const top = bodyTop - header;
  return motion.revealOffset(Math.max(0, top - args.sectionIndex * header));
}

const SECTION = ".den-worker-transcript-section";

/** Height of the pinned title stack above an entry: its own section's title and every one above it. */
export function drawerPinnedClearance(entry: Element): number {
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
