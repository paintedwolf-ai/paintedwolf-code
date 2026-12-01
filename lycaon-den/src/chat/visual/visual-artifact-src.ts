import { createEffect, createMemo, createSignal } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";

import { visualArtifactSrc, visualArtifactSrcSync } from "./visual-artifact-cache.ts";

/** Resolves the URL for the mounted media's exact session and artifact. */
export function useVisualArtifactSource(
  client: () => LycaonClient | null | undefined,
  sessionId: () => string,
  artifactId: () => string,
) {
  const request = createMemo(() => {
    const connection = client();
    const session = sessionId().trim();
    const artifact = artifactId().trim();
    return connection && session && artifact ? { connection, session, artifact } : undefined;
  }, { equals: (a, b) => a?.connection === b?.connection && a?.session === b?.session && a?.artifact === b?.artifact });
  type Request = NonNullable<ReturnType<typeof request>>;
  const [settled, setSettled] = createSignal<{ request: Request; url?: string; error?: unknown }>();
  createEffect(request, current => {
    if (!current) return;
    let active = true;
    void Promise.resolve().then(() => {
      if (active) return visualArtifactSrc(current.connection, current.session, current.artifact);
    }).then(
      url => { if (active) setSettled({ request: current, url }); },
      error => { if (active) setSettled({ request: current, error }); },
    );
    return () => { active = false; };
  });
  const currentResult = () => {
    const result = settled();
    return result?.request === request() ? result : undefined;
  };
  const error = () => currentResult()?.error;
  const src = () => {
    if (error() !== undefined) return;
    return currentResult()?.url ?? visualArtifactSrcSync(sessionId(), artifactId());
  };
  return { src, error, request };
}
