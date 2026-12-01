import { createSignal } from "solid-js";
import type {
  EnsureNotificationPermissionResult,
  NotificationDeliveryOutcome,
} from "../../platform/desktop/notifications.ts";
import type { DenNotificationPrefs } from "../../../shared/app-state-types.ts";
import {
  getAppStateSnapshot,
} from "../../store/app-state-snapshot.ts";
import { persistAppStateInBackground } from "../../store/app-state-background-write.ts";

const DEFAULT_ON = true;

let currentPrefs = resolveNotificationPrefs();
const [prefsVersion, bumpPrefsVersion] = createSignal(0);
const [permissionResult, setPermissionResult] = createSignal<EnsureNotificationPermissionResult | null>(null);
const [deliveryOutcome, setDeliveryOutcome] = createSignal<NotificationDeliveryOutcome | null>(null);

export function notificationsEnabledPref(): boolean {
  prefsVersion();
  return currentPrefs.enabled;
}

export function notificationFinishedPref(): boolean {
  prefsVersion();
  return currentPrefs.finished;
}

export function notificationNeedsYouPref(): boolean {
  prefsVersion();
  return currentPrefs.needsYou;
}

export function notificationNeedsApprovalPref(): boolean {
  prefsVersion();
  return currentPrefs.needsApproval;
}

export function notificationPermissionResult(): EnsureNotificationPermissionResult | null {
  return permissionResult();
}

export function recordNotificationPermission(result: EnsureNotificationPermissionResult | null): void {
  setPermissionResult(result);
}

/** Outcome of the most recent test notification. */
export function notificationDeliveryOutcome(): NotificationDeliveryOutcome | null {
  return deliveryOutcome();
}

export function recordNotificationDelivery(outcome: NotificationDeliveryOutcome | null): void {
  setDeliveryOutcome(outcome);
}

function resolveNotificationsEnabled(
  prefs?: DenNotificationPrefs,
): boolean {
  return prefs?.enabled ?? DEFAULT_ON;
}

function resolveNotificationFinished(
  prefs?: DenNotificationPrefs,
): boolean {
  return prefs?.finished ?? DEFAULT_ON;
}

function resolveNotificationNeedsYou(
  prefs?: DenNotificationPrefs,
): boolean {
  return prefs?.needsYou ?? DEFAULT_ON;
}

function resolveNotificationNeedsApproval(
  prefs?: DenNotificationPrefs,
): boolean {
  return prefs?.needsApproval ?? DEFAULT_ON;
}

/** Omitted event preferences default to enabled. */
export function resolveNotificationPrefs(
  prefs?: DenNotificationPrefs,
): Required<DenNotificationPrefs> {
  return {
    enabled: resolveNotificationsEnabled(prefs),
    finished: resolveNotificationFinished(prefs),
    needsYou: resolveNotificationNeedsYou(prefs),
    needsApproval: resolveNotificationNeedsApproval(prefs),
  };
}

function publishPrefs(next: Required<DenNotificationPrefs>): void {
  if (next.enabled === currentPrefs.enabled && next.finished === currentPrefs.finished
    && next.needsYou === currentPrefs.needsYou && next.needsApproval === currentPrefs.needsApproval) return;
  currentPrefs = next;
  bumpPrefsVersion(value => value + 1);
}

export function syncNotificationPrefsFromSnapshot(): void {
  publishPrefs(resolveNotificationPrefs(getAppStateSnapshot().notifications));
}

export function notificationPrefsLive(): DenNotificationPrefs {
  prefsVersion();
  return { ...currentPrefs };
}

async function persistKey(
  key: keyof DenNotificationPrefs,
  value: boolean,
): Promise<void> {
  publishPrefs({ ...currentPrefs, [key]: value });
  await persistAppStateInBackground({
    notifications: {
      ...getAppStateSnapshot().notifications,
      [key]: value,
    },
  });
}

export async function saveNotificationsEnabled(value: boolean): Promise<void> {
  await persistKey("enabled", value);
}

export async function saveNotificationFinished(value: boolean): Promise<void> {
  await persistKey("finished", value);
}

export async function saveNotificationNeedsYou(value: boolean): Promise<void> {
  await persistKey("needsYou", value);
}

export async function saveNotificationNeedsApproval(
  value: boolean,
): Promise<void> {
  await persistKey("needsApproval", value);
}
