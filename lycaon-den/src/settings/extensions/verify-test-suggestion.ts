import { createEffect, createSignal, onCleanup } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { VerifySettingsResponse } from "../../api/types.ts";
import { VERIFY_SUGGESTION_STATE } from "../../api/vocab.generated.ts";
import { reportSurfaceFailure, type SurfaceFailureCopy } from "../../notices/surface-failure.ts";
import type { AppStore } from "../../store/app-state-model.ts";

const VERIFY_SUGGESTION_FAILURE: SurfaceFailureCopy = {
  code: "verify_test_suggestion_failed",
  title: "Could not update test command",
  suggestedAction: "Try again or open Tests settings to configure it.",
};

export type VerifyTestSuggestion = {
  /** The command the host detected, or "" when there is nothing to suggest. */
  detectedCommand: () => string;
  /** Where it was detected — falls back to generic copy the card can print. */
  detectedSource: () => string;
  /** True only while the host says this project should be asked. */
  suggesting: () => boolean;
  busy: () => boolean;
  accept: () => Promise<void>;
  dismiss: () => Promise<void>;
};

// Presence is host `suggestion_state`. A card that fetched on mount would
// request once per dock read.
export function createVerifyTestSuggestion(args: {
  /** Reactive: null until the backend is connected. */
  client: () => LycaonClient | null;
  appStore: AppStore;
  projectId: () => string;
}): VerifyTestSuggestion {
  const [doc, setDoc] = createSignal<VerifySettingsResponse | null>(null);
  const [busy, setBusy] = createSignal(false);
  // Answers land out of order when the project, client, or revision changes
  // mid-flight; only the newest generation may write.
  let loadSerial = 0;
  let writeToken = 0;
  onCleanup(() => { writeToken++; });

  // Re-fetch when async detection publishes a settings event.
  createEffect(
    () => [args.client(), args.projectId(), args.appStore.state.verifyDetectRevision] as const,
    ([client, projectId], previous) => {
      const serial = ++loadSerial;
      if (previous && (previous[0] !== client || previous[1] !== projectId)) {
        writeToken++;
        setBusy(false);
        setDoc(null);
      }
      if (!client || !projectId) {
        writeToken++;
        setBusy(false);
        setDoc(null);
        return;
      }
      void (async () => {
        try {
          const next = await client.getVerifySettings(projectId);
          if (serial === loadSerial) setDoc(next);
        } catch {
          if (serial === loadSerial) setDoc(null);
        }
      })();
      return () => { loadSerial++; };
    },
  );

  const detectedCommand = () => doc()?.detected_command?.trim() ?? "";
  const suggesting = () =>
    doc()?.suggestion_state === VERIFY_SUGGESTION_STATE.SUGGEST && detectedCommand() !== "";

  const write = async (
    run: (client: LycaonClient, projectId: string) => Promise<VerifySettingsResponse>,
  ) => {
    const client = args.client();
    const projectId = args.projectId();
    if (!client || !projectId || busy()) return;
    const serial = ++loadSerial;
    const token = ++writeToken;
    setBusy(true);
    try {
      const next = await run(client, projectId);
      // Only commit if this write is still the latest generation for the
      // active client and project; a switch, reconnect, disposal, or newer
      // invalidation supersedes it.
      if (serial === loadSerial && client === args.client() && projectId === args.projectId()) {
        setDoc(next);
      }
    } catch (err) {
      if (token === writeToken && client === args.client() && projectId === args.projectId()) {
        reportSurfaceFailure(VERIFY_SUGGESTION_FAILURE, err, projectId);
      }
      throw err;
    } finally {
      if (token === writeToken) setBusy(false);
    }
  };

  return {
    detectedCommand,
    detectedSource: () => doc()?.detected_source?.trim() ?? "",
    suggesting,
    busy,
    accept: async () => {
      const command = detectedCommand();
      if (!command) return;
      await write((client, projectId) =>
        client.updateVerifySettings({ test: command }, projectId),
      );
    },
    dismiss: () =>
      write((client, projectId) =>
        client.dismissVerifySettings({ dismissed: true }, projectId),
      ),
  };
}
