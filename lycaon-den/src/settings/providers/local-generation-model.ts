import type { LocalGenerationStatus, ProviderMeta } from "../../api/types.ts";

const STATES = {
  downloading: { label: "Installing", detail: "The model is being installed on this device." },
  opted_out: { label: "No local model", detail: "Choose a tier to use a local model." },
  idle: { label: "Not loaded", detail: "The included model will load when you send a prompt." },
  loading: { label: "Loading", detail: "The included model is loading." },
  ready: { label: "Ready", detail: "The included model is ready on this device." },
  repairing: { label: "Repairing", detail: "The included model is being restored from verified model files." },
  unavailable: { label: "Unavailable", detail: "The included model could not start." },
  repair_required: { label: "Repair needed", detail: "The installed model needs repair." },
  insufficient_memory: { label: "Not enough memory", detail: "There is not enough memory to load the included model." },
  stopped: { label: "Stopped", detail: "The local model service has stopped." },
} satisfies Record<LocalGenerationStatus["state"], { label: string; detail: string }>;

export function localModelWaitingForMemory(status?: LocalGenerationStatus): boolean {
  return status?.state === "insufficient_memory" && status.recovery_action === "none";
}

export function localGenerationView(provider: Pick<ProviderMeta, "local_runtime">) {
  const status = provider.local_runtime;
  const state = status?.state ?? "unavailable";
  const replace = state === "repair_required" && status?.recovery_action !== "repair";
  const action = replace ? "none" : status?.recovery_action ?? "none";
  const waitingForMemory = localModelWaitingForMemory(status);
  const presentation = waitingForMemory
    ? { label: "Waiting for memory", detail: "The included model will load when enough memory is available." }
    : STATES[state];
  return {
    ...presentation,
    detail: replace ? "Download the model again or import a signed offline bundle." : presentation.detail,
    waitingForMemory,
    ready: state === "ready",
    action,
    actionLabel: action === "repair" ? "Repair model" : state === "idle" ? "Load model" : "Try again",
    reinstall: action === "reinstall",
    busy: state === "loading" || state === "repairing" || state === "downloading",
  };
}

export function localModelDisplayName(provider: ProviderMeta | undefined, model?: string) {
  return provider?.local_runtime?.available_models?.find(tier => tier.id === model)?.display_name;
}
