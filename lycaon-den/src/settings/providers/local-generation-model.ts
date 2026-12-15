import type { LocalGenerationStatus, ProviderMeta } from "../../api/types.ts";
import { LOCAL_RUNTIME_STATE } from "../../api/vocab.generated.ts";

const STATES = {
  downloading: { label: "Installing", detail: "The model is being installed on this device." },
  opted_out: { label: "No local model", detail: "Choose a size to use a local model." },
  idle: { label: "Not loaded", detail: "The local model will load when you send a prompt." },
  loading: { label: "Loading", detail: "The local model is loading." },
  ready: { label: "Ready", detail: "The local model is ready on this device." },
  repairing: { label: "Repairing", detail: "The local model is being restored from verified model files." },
  unavailable: { label: "Unavailable", detail: "The local model could not start." },
  repair_required: { label: "Repair needed", detail: "The installed model needs repair." },
  insufficient_memory: { label: "Not enough memory", detail: "There is not enough memory to load the local model." },
  stopped: { label: "Stopped", detail: "The local model service has stopped." },
} satisfies Record<LocalGenerationStatus["state"], { label: string; detail: string }>;

const ABSENT_PRESENTATION = {
  label: "Unavailable",
  detail: "The local model could not start.",
};

const UNKNOWN_PRESENTATION = {
  label: "Unknown",
  detail: "The local model status is unknown.",
};

export function localModelWaitingForMemory(status?: LocalGenerationStatus): boolean {
  return status?.state === LOCAL_RUNTIME_STATE.INSUFFICIENT_MEMORY && status.recovery_action === "none";
}

export function localGenerationView(provider: Pick<ProviderMeta, "local_runtime">) {
  const status = provider.local_runtime;
  const state = status?.state;
  const replace = state === LOCAL_RUNTIME_STATE.REPAIR_REQUIRED && status?.recovery_action !== "repair";
  const action = replace ? "none" : status?.recovery_action ?? "none";
  const waitingForMemory = localModelWaitingForMemory(status);
  const presentation = waitingForMemory
    ? { label: "Waiting for memory", detail: "The local model will load when enough memory is available." }
    : state === undefined
      ? ABSENT_PRESENTATION
      : Object.hasOwn(STATES, state)
        ? STATES[state]
        : UNKNOWN_PRESENTATION;
  return {
    ...presentation,
    detail: replace ? "Download the model again or import a signed offline bundle." : presentation.detail,
    waitingForMemory,
    ready: state === LOCAL_RUNTIME_STATE.READY,
    action,
    actionLabel: action === "repair" ? "Repair model" : state === LOCAL_RUNTIME_STATE.IDLE ? "Load model" : "Try again",
    reinstall: action === "reinstall",
    busy:
      state === LOCAL_RUNTIME_STATE.LOADING ||
      state === LOCAL_RUNTIME_STATE.REPAIRING ||
      state === LOCAL_RUNTIME_STATE.DOWNLOADING,
  };
}

export function localModelDisplayName(provider: ProviderMeta | undefined, model?: string) {
  return provider?.local_runtime?.available_models?.find(tier => tier.id === model)?.display_name;
}
