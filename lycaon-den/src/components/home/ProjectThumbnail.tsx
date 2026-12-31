import { For, Show, createEffect, createSignal, onCleanup } from "solid-js";
import { afterPaint } from "../../ui/surface-reveal.ts";

type Props = {
  seed: string;
  src?: string | null;
  /** True while a live cover may still arrive. */
  pending?: boolean;
};

/** Number of CSS-defined placeholder tint buckets. */
export const PROJECT_THUMB_TINT_COUNT = 5;

/** Deterministic tint bucket for a project seed. */
export function tintIndexFor(seed: string): number {
  let h = 0;
  for (let i = 0; i < seed.length; i += 1) {
    h = (h * 31 + seed.charCodeAt(i)) >>> 0;
  }
  return h % PROJECT_THUMB_TINT_COUNT;
}

/** Reveals the placeholder or live cover after loading settles. */
export function ProjectThumbnail(props: Props) {
  const tint = () => tintIndexFor(props.seed);
  const widths = () => {
    let h = 0;
    for (let i = 0; i < props.seed.length; i += 1) h = (h * 17 + props.seed.charCodeAt(i)) >>> 0;
    return [62 + (h % 28), 84 - (h % 18), 70 + (h % 22)];
  };
  const [liveReady, setLiveReady] = createSignal(false);
  const [liveFailed, setLiveFailed] = createSignal(false);
  const [placeholderReady, setPlaceholderReady] = createSignal(false);
  let revealGen = 0;
  let cancelReveal: (() => void) | undefined;

  const bumpReveal = () => {
    revealGen += 1;
    cancelReveal?.();
    cancelReveal = undefined;
    setLiveReady(false);
    setLiveFailed(false);
    return revealGen;
  };

  const scheduleLiveReveal = () => {
    const gen = revealGen;
    cancelReveal?.();
    cancelReveal = afterPaint(() => {
      if (gen === revealGen) setLiveReady(true);
    });
  };

  const handleLiveError = () => {
    const gen = revealGen;
    cancelReveal?.();
    setLiveReady(false);
    setLiveFailed(true);
    cancelReveal = afterPaint(() => {
      if (gen === revealGen) setPlaceholderReady(true);
    });
  };

  createEffect(() => [props.src, props.pending === true] as const, ([src, pending]) => {
    const gen = bumpReveal();
    if (src || pending) {
      setPlaceholderReady(false);
      return;
    }
    return afterPaint(() => {
      if (gen === revealGen) setPlaceholderReady(true);
    });
  });

  onCleanup(() => {
    cancelReveal?.();
  });

  const showLive = () => !!props.src && !liveFailed() && liveReady();

  return (
    <div
      class="project-thumb-stack"
      data-testid="project-thumbnail"
      data-pending={props.pending === true ? "true" : undefined}
      data-placeholder-ready={placeholderReady() ? "true" : undefined}
      data-live-ready={showLive() ? "true" : undefined}
    >
      <div
        class={["project-thumb project-thumb--placeholder", {
          "project-thumb--ready": placeholderReady() && !showLive(),
        }]}
        data-tint={tint()}
        aria-hidden={showLive() ? "true" : undefined}
      >
        <div class="project-thumb__dots">
          <For each={[0, 1, 2]}>{() => <span />}</For>
        </div>
        <div class="project-thumb__bar" />
        <For each={widths()}>
          {(w) => <div class="project-thumb__line" style={{ width: `${w}%` }} />}
        </For>
      </div>
      <Show when={!liveFailed() && props.src ? props.src : undefined}>
        {(src) => (
          <img
            class={["project-thumb project-thumb--live", { "project-thumb--live-ready": liveReady() }]}
            data-testid="project-thumbnail-live"
            src={src()}
            alt=""
            loading="lazy"
            ref={(el) => {
              if (!el || !el.complete) return;
              if (el.naturalWidth > 0) scheduleLiveReveal();
              else handleLiveError();
            }}
            onLoad={() => scheduleLiveReveal()}
            onError={() => handleLiveError()}
          />
        )}
      </Show>
    </div>
  );
}
