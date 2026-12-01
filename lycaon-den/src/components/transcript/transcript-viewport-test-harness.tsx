import {
  createEffect,
  createSignal,
} from "solid-js";
import type { ComponentProps } from "@solidjs/web";
import {
  TranscriptViewportProvider,
  createTranscriptViewportController,
  registerTranscriptViewport,
} from "../../chat/stream/transcript-viewport.tsx";
import { type TranscriptViewportController } from "../../chat/stream/transcript-viewport-types.ts";
import {
  bindScrollportMotion,
  unbindScrollportMotion,
} from "../../platform/scrolling/scrollport-motion.ts";
import { ChatSpanBlocks as ChatSpanBlocksView } from "./ChatSpanBlocks.tsx";
import { SessionTranscript as SessionTranscriptView } from "./SessionTranscript.tsx";

function TranscriptViewportTestBoundary(
  props: {
    viewport: TranscriptViewportController;
    render: () => ReturnType<typeof SessionTranscriptView>;
  },
) {
  const [host, setHost] = createSignal<HTMLDivElement>();
  const [ready, setReady] = createSignal(false);
  createEffect(host, (element) => {
    if (!element) return;
    bindScrollportMotion(element, element, element);
    props.viewport.attachStream(element);
    const unregister = registerTranscriptViewport(props.viewport);
    setReady(true);
    return () => {
      unregister();
      props.viewport.attachStream(null);
      unbindScrollportMotion(element);
    };
  });
  return (
    <TranscriptViewportProvider value={props.viewport}>
      <div class="den-chat-stream" ref={setHost}>
        {ready() ? props.render() : null}
      </div>
    </TranscriptViewportProvider>
  );
}

export function SessionTranscript(
  props: ComponentProps<typeof SessionTranscriptView>,
) {
  const viewport = createTranscriptViewportController({
    sessionId: () => props.sessionId?.trim() || "test-session",
  });
  return (
    <TranscriptViewportTestBoundary
      viewport={viewport}
      render={() => <SessionTranscriptView {...props} />}
    />
  );
}

export function ChatSpanBlocks(props: ComponentProps<typeof ChatSpanBlocksView>) {
  const viewport = createTranscriptViewportController({
    sessionId: () => props.sessionId.trim() || "test-session",
  });
  return (
    <TranscriptViewportTestBoundary
      viewport={viewport}
      render={() => <ChatSpanBlocksView {...props} />}
    />
  );
}
