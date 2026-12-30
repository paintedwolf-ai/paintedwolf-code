import { SECRET_SPAN_COPY } from "./secret-span-copy.ts";

/** User-facing error from marking a secret. */
export class MarkSecretFailure extends Error {
  readonly unresolvedCleanup: boolean;
  constructor(message: string, options?: { unresolvedCleanup?: boolean }) {
    super(message);
    this.name = "MarkSecretFailure";
    this.unresolvedCleanup = options?.unresolvedCleanup === true;
  }
}

/** Returns safe user-facing failure copy. */
export function markFailureMessage(error: unknown): string {
  return error instanceof MarkSecretFailure
    ? error.message
    : SECRET_SPAN_COPY.markFailed;
}
