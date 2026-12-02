import { createEffect, createSignal } from "solid-js";
import {
  isStreamNearBottom,
  streamTranscriptEl,
  subscribeStreamScroll,
} from "./stream-scroll.ts";
import { useTranscriptViewport } from "./transcript-viewport.tsx";

export function StreamScrollJump() {
  const viewport = useTranscriptViewport();
  const [visible, setVisible] = createSignal(false);

  createEffect(() => {
    const el = viewport?.stream();
    // Following keeps the latest message in view.
    if (!el || viewport?.following() !== false) return;
    return { el, detached: !viewport.presentsLiveTail() };
  }, target => {
    if (!target) {
      setVisible(false);
      return;
    }
    let frame: number | undefined;
    // The end of history before a gap is not the latest message.
    const { el, detached } = target;
    const sync = () => {
      if (frame !== undefined) cancelAnimationFrame(frame);
      frame = undefined;
      setVisible(detached || !isStreamNearBottom(el));
    };
    const schedule = () => {
      if (frame === undefined) frame = requestAnimationFrame(sync);
    };
    // Scroll subscribers already share the read phase before virtual rows change.
    const unsubscribe = subscribeStreamScroll(el, sync);
    // Content arriving below the reader offers the jump without a scroll.
    const ro = new ResizeObserver(schedule);
    ro.observe(streamTranscriptEl(el));
    schedule();
    return () => {
      unsubscribe();
      ro.disconnect();
      if (frame !== undefined) cancelAnimationFrame(frame);
    };
  });

  const onJump = () => {
    viewport?.jumpToTail(true);
  };

  return (
    <button
      type="button"
      class={["den-chat-stream-jump", { "den-chat-stream-jump--visible": visible() }]}
      data-testid="stream-scroll-jump"
      aria-label="Scroll to latest messages"
      aria-hidden={!visible() ? "true" : "false"}
      tabindex={visible() ? 0 : -1}
      onClick={onJump}
    >
      <span class="den-chat-stream-jump-icon" aria-hidden="true" />
    </button>
  );
}
