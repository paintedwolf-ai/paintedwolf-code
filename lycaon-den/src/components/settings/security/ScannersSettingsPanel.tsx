import {
  settingAnchor,
  settingLabel,
} from "../../../settings/settings-registry.ts";
import { ChromeDragSurface } from "../../shell/ChromeDragSurface.tsx";
import { ShowLatest } from "../../primitives/ShowLatest.tsx";
import { createSurfaceQuery } from "../../../ui/surface-query.ts";
import { chromeProps } from "../../../styling/ui-chrome.ts";
import { For, Show, createEffect, createMemo, createSignal, onCleanup } from "solid-js";
import { ResidentPortal } from "../../primitives/ResidentPortal.tsx";
import type { LycaonClient } from "../../../api/client.ts";
import type {
  UpdateSecurityScannersSettingsRequest,
  ScannerCheckRow,
} from "../../../api/types.ts";
import { InlineNotice } from "../../../notices/InlineNotice.tsx";
import { noticeFromCaught, noticeFromInput, type AppNotice } from "../../../notices/notice-model.ts";
import { APP_SCOPE } from "../../../notices/notice-scope.ts";
import { createSettingsWriter } from "../settings-write-error.ts";
import { createModalFocusTrap } from "../../../platform/interaction/modal-focus-trap.ts";
import {
  SCANNER_SLOTS,
  scannerMissingBinary,
  slotCandidates,
  type ScannerSlot,
  type SlotCandidate,
} from "../../../settings/extensions/scanners-catalog-model.ts";
import {
  SCANNERS_SETTINGS_COPY as C,
  scannerSlotLabel,
} from "../../../settings/extensions/scanners-settings-copy.ts";
import { DenButton } from "../../primitives/DenButton.tsx";
import { DenField } from "../../primitives/DenField.tsx";
import { DenInput } from "../../primitives/DenInput.tsx";
import { DenNumberInput } from "../../primitives/DenNumberInput.tsx";
import { Scrollport } from "../../primitives/Scrollport.tsx";
import { SecurityScannersIcon, SettingsEditorTitle } from "../SettingsEditorTitle.tsx";
import { SettingsListChrome } from "../SettingsListChrome.tsx";
import { SettingsListPanel } from "../SettingsListPanel.tsx";
import { SettingsScopeLede } from "../SettingsScopeLede.tsx";
import { renderDeviceScannerPreferences } from "./DeviceScannerPreferences.tsx";
import { ProjectSettingsOverrideControl } from "../ProjectSettingsOverrideControl.tsx";
import { PROJECT_SETTINGS_OVERLAY_COPY } from "../../../settings/security/project-settings-overlay-copy.ts";

import {
  DEFAULT_SCAN_RUNTIME_FORM,
  SCANNER_SLOT_SETTINGS,
  emptyCustomDraft,
  scannerScopeKind,
} from "./scanners-panel-model.ts";

type Props = {
  client: LycaonClient;
  projectId?: string;
  alwaysProjectScope?: boolean;
  counterpartLabel?: string;
  onOpenCounterpart?: () => void;
  onEnabledChange?: (enabled: boolean) => void;
};

export function ScannersSettingsPanel(props: Props) {
  let mutationSeq = 0;
  const unresolvedCreated = new WeakMap<LycaonClient, Map<string, number>>();
  const recordUnresolved = (client: LycaonClient, id: string) => {
    let entries = unresolvedCreated.get(client);
    if (!entries) {
      entries = new Map<string, number>();
      unresolvedCreated.set(client, entries);
    }
    entries.set(id, ++mutationSeq);
  };
  const hasUnresolved = (client: LycaonClient, id: string) => {
    const createdSeq = unresolvedCreated.get(client)?.get(id);
    if (createdSeq === undefined) return false;
    const accepted = scannerQuery.value();
    if (accepted && accepted.client === client && createdSeq <= accepted.fetchSeq) {
      unresolvedCreated.get(client)?.delete(id);
      return false;
    }
    return true;
  };
  const clearUnresolved = (client: LycaonClient, id: string) => {
    unresolvedCreated.get(client)?.delete(id);
  };

  const scannerQuery = createSurfaceQuery({
    name: "scanner-settings",
    source: () => ({ client: props.client, key: props.alwaysProjectScope ? props.projectId ?? "global" : "global", projectId: props.alwaysProjectScope ? props.projectId : undefined }),
    load: async ({ client, projectId }) => {
      const fetchSeq = mutationSeq;
      const [product, catalog, known] = await Promise.all([
        client.getSecurityScannersSettings(),
        projectId ? client.listProjectScanners(projectId) : client.listScanners(),
        client.listScannerCatalog(),
      ]);
      return { product, catalog, known: known.scanners, client, fetchSeq };
    },
  });
  const product = () => scannerQuery.value()?.product;
  const catalog = () => scannerQuery.value()?.catalog;
  const known = () => scannerQuery.value()?.known ?? [];
  const loading = scannerQuery.loading;
  const loadError = () => scannerQuery.error() ? catchNotice(scannerQuery.cause(), C.loadError) : undefined;
  const [saving, setSaving] = createSignal(false);
  const [saveError, setSaveError] = createSignal<AppNotice | undefined>();
  const [overrideBusy, setOverrideBusy] = createSignal(false);

  const [pickerSlot, setPickerSlot] = createSignal<ScannerSlot | undefined>();
  const [customOpen, setCustomOpen] = createSignal(false);
  const [customDraft, setCustomDraft] = createSignal(emptyCustomDraft());
  const [commandText, setCommandText] = createSignal("");
  const [addError, setAddError] = createSignal<AppNotice | undefined>();
  let pickerDialogRef: HTMLDivElement | undefined;
  let customDialogRef: HTMLDivElement | undefined;

  createModalFocusTrap(
    () => pickerSlot() !== undefined,
    () => pickerDialogRef,
    {
      onEscape: () => {
        if (!saving()) setPickerSlot(undefined);
      },
    },
  );
  createModalFocusTrap(customOpen, () => customDialogRef, {
    onEscape: () => {
      if (!saving()) setCustomOpen(false);
    },
  });

  const [installCheckRows, setInstallCheckRows] = createSignal<
    ScannerCheckRow[] | undefined
  >();
  const [installChecking, setInstallChecking] = createSignal(false);
  const [installCheckError, setInstallCheckError] = createSignal<AppNotice | undefined>();
  const catchNotice = (err: unknown, fallback: string) =>
    noticeFromCaught(err, APP_SCOPE, { title: fallback, message: fallback });
  const copyNotice = (message: string) =>
    noticeFromInput({ title: message, message }, APP_SCOPE);

  const projectLocal = () => props.alwaysProjectScope === true;
  const scopedProjectId = () => (projectLocal() ? props.projectId : undefined);
  let disposed = false;
  onCleanup(() => {
    disposed = true;
  });
  let scopeGen = 0;
  let lastScopeKey: string | undefined;
  let lastClient: LycaonClient | undefined;
  createEffect(
    () => [props.client, `${projectLocal() ? "project" : "device"}:${scopedProjectId() ?? ""}`] as const,
    ([client, scopeKey]) => {
      if (lastScopeKey !== undefined && (lastScopeKey !== scopeKey || lastClient !== client)) {
        scopeGen += 1;
        setPickerSlot(undefined);
        setCustomOpen(false);
        setCustomDraft(emptyCustomDraft());
        setCommandText("");
        setAddError(undefined);
        setSaveError(undefined);
        setSaving(false);
        setOverrideBusy(false);
        setInstallChecking(false);
        setInstallCheckRows(undefined);
        setInstallCheckError(undefined);
      }
      lastScopeKey = scopeKey;
      lastClient = client;
    },
  );

  const reload = async () => {
    const next = await scannerQuery.refresh();
    if (next === undefined && scannerQuery.cause() !== undefined) {
      throw scannerQuery.cause();
    }
    return next;
  };
  createEffect(() => [product(), props.onEnabledChange] as const, ([current, onEnabledChange]) => {
    if (current) onEnabledChange?.(current.enabled);
  });

  const engines = () => catalog()?.scanners ?? [];
  const featureEnabled = () => product()?.enabled ?? true;
  const pathHint = () =>
    catalog()?.user_scanners_path?.trim() || C.pathHintFallback;
  const customRuntime = () => customDraft().runtime ?? DEFAULT_SCAN_RUNTIME_FORM;

  const installCheckById = createMemo(() => {
    const map = new Map<string, ScannerCheckRow>();
    for (const row of installCheckRows() ?? []) map.set(row.scanner_id, row);
    return map;
  });

  const candidatesFor = (slot: ScannerSlot) =>
    slotCandidates(slot, engines(), known());

  const selectedFor = (slot: ScannerSlot): SlotCandidate | undefined =>
    candidatesFor(slot).find((c) => c.current);

  const projectOverrideEnabled = () =>
    engines().some((s) => s.catalog_source === "project");

  const followingSummary = () => {
    const names = SCANNER_SLOTS.map((slot) => selectedFor(slot)?.label).filter(
      Boolean,
    );
    return names.length ? names.join(" · ") : C.slotEmpty;
  };

  const writer = createSettingsWriter({
    client: () => props.client,
    projectId: () => scopedProjectId(),
    showInline: (message, err, phase) =>
      setSaveError(phase === "write" ? catchNotice(err, C.saveError) : copyNotice(message)),
  });

  const applyProjectOverride = async (enabled: boolean) => {
    const projectId = scopedProjectId();
    if (!projectId || enabled === projectOverrideEnabled()) return;
    const opGen = scopeGen;
    setOverrideBusy(true);
    setSaveError(undefined);
    await writer.run({
      setting: "Project security scanners",
      write: async ({ client }) => {
        if (enabled) {
          for (const scanner of engines()) {
            await client.updateProjectScanner(projectId, scanner.id, {
              enabled: scanner.enabled,
            });
          }
        } else {
          await client.deleteProjectScanners(projectId);
        }
      },
      reload: () => reload(),
      isVisible: () => !disposed && opGen === scopeGen,
      formatError: (err) => catchNotice(err, C.saveError).message,
      onError: (_err, attempt) => {
        if (attempt.isCurrent() && opGen === scopeGen) {
          void reload().catch(() => undefined);
        }
      },
      onFinally: (attempt) => {
        if (attempt.isCurrent() && opGen === scopeGen) setOverrideBusy(false);
      },
    });
  };

  const listVisible = () => !projectLocal() || projectOverrideEnabled();

  const persistProduct = async (next: UpdateSecurityScannersSettingsRequest) => {
    const opGen = scopeGen;
    const target = scannerQuery.capture();
    setSaving(true);
    setSaveError(undefined);
    await writer.run({
      setting: "Security scanners",
      write: ({ client }) => client.updateSecurityScannersSettings(next),
      onSuccess: (updated, attempt) => {
        if (!attempt.isCurrent() || opGen !== scopeGen) return;
        const current = scannerQuery.value();
        if (current) target.publish({ ...current, product: updated });
        props.onEnabledChange?.(updated.enabled);
      },
      reload: () => reload(),
      isVisible: () => !disposed && opGen === scopeGen,
      formatError: (err) => catchNotice(err, C.saveError).message,
      onFinally: (attempt) => {
        if (attempt.isCurrent() && opGen === scopeGen) setSaving(false);
      },
    });
  };

  const chooseCandidate = async (slot: ScannerSlot, candidate: SlotCandidate) => {
    const opGen = scopeGen;
    const projectId = scopedProjectId();
    let created = false;
    let writeClient: typeof props.client;
    setSaving(true);
    setSaveError(undefined);
    await writer.run({
      setting: "Security scanner selection",
      write: async ({ client, isCurrent }) => {
        writeClient = client;
        if (!candidate.scanner && !hasUnresolved(client, candidate.id)) {
          await client.createScanner({ source: "catalog", catalog_id: candidate.id });
          recordUnresolved(client, candidate.id);
          if (!isCurrent() || opGen !== scopeGen) {
            if (!disposed) {
              if (props.client === client) void reload().catch(() => undefined);
            }
            return false;
          }
          created = true;
        }
        if (projectId) {
          await client.updateProjectScanner(projectId, candidate.id, {
            enabled: true,
          });
        } else {
          await client.replaceScannerSlot(slot, candidate.id);
        }
        return true;
      },
      onSuccess: (completed, attempt) => {
        if (!completed || !attempt.isCurrent() || opGen !== scopeGen) return;
        setPickerSlot(undefined);
      },
      reload: async (completed) => {
        if (!completed) return;
        await reload();
        if (writeClient) clearUnresolved(writeClient, candidate.id);
      },
      onError: (_err, attempt) => {
        if (attempt.isCurrent() && opGen === scopeGen && created) {
          recordUnresolved(attempt.client, candidate.id);
          void reload().catch(() => undefined);
        }
      },
      isVisible: () => !disposed && opGen === scopeGen,
      formatError: (err) => catchNotice(err, C.saveError).message,
      onFinally: (attempt) => {
        if (attempt.isCurrent() && opGen === scopeGen) setSaving(false);
      },
    });
  };

  const removeScanner = async (id: string) => {
    const opGen = scopeGen;
    setSaving(true);
    setSaveError(undefined);
    await writer.run({
      setting: "Security scanner removal",
      write: async ({ client }) => {
        await client.deleteScanner(id);
        clearUnresolved(client, id);
      },
      reload: () => reload(),
      isVisible: () => !disposed && opGen === scopeGen,
      formatError: (err) => catchNotice(err, C.deleteError).message,
      onFinally: (attempt) => {
        if (attempt.isCurrent() && opGen === scopeGen) setSaving(false);
      },
    });
  };

  const checkInstalls = async () => {
    const opGen = scopeGen;
    const client = props.client;
    const isCurrent = () => !disposed && opGen === scopeGen && props.client === client;
    setInstallChecking(true);
    setInstallCheckError(undefined);
    try {
      const res = await client.checkScanners();
      if (!isCurrent()) return;
      setInstallCheckRows(res.rows);
    } catch (err) {
      if (isCurrent()) setInstallCheckError(catchNotice(err, C.checkInstallsError));
    } finally {
      if (isCurrent()) setInstallChecking(false);
    }
  };

  const submitCustom = async () => {
    const draft = customDraft();
    const command = commandText().trim().split(/\s+/).filter(Boolean);
    if (!draft.id.trim() || command.length === 0) {
      setAddError(copyNotice(C.createError));
      return;
    }
    if (!command.some((arg) => arg.includes("{{scan_target}}"))) {
      setAddError(copyNotice(C.commandMissingScanTarget));
      return;
    }
    const runtime = customRuntime();
    if (
      ![runtime.soft_limit_sec, runtime.cpu_units, runtime.parallelism].every(
        (value) => Number.isInteger(value) && value > 0,
      ) ||
      !Number.isInteger(runtime.hard_limit_sec) || runtime.hard_limit_sec < 0 ||
      (runtime.hard_limit_sec > 0 && runtime.hard_limit_sec < runtime.soft_limit_sec) ||
      runtime.cpu_units > 8 ||
      runtime.parallelism > 16
    ) {
      setAddError(copyNotice(C.runtimeInvalid));
      return;
    }
    const opGen = scopeGen;
    const slot = pickerSlot() ?? "sast";
    setSaving(true);
    setAddError(undefined);
    await writer.run({
      setting: "Custom security scanner",
      write: ({ client }) =>
        client.createScanner({
          source: "custom",
          id: draft.id.trim(),
          engine: draft.id.trim(),
          scope_kind: scannerScopeKind(slot),
          command,
          output_parser: draft.output_parser,
          categories: [slot],
          label: draft.label?.trim() || undefined,
          runtime: {
            soft_limit_ms: runtime.soft_limit_sec * 1000,
            hard_limit_ms: runtime.hard_limit_sec * 1000,
            cpu_units: runtime.cpu_units,
            parallelism: runtime.parallelism,
          },
        }),
      reload: async (_res, attempt) => {
        await reload();
        if (!attempt.isCurrent() || opGen !== scopeGen) return;
        setCustomOpen(false);
        setCustomDraft(emptyCustomDraft());
        setCommandText("");
      },
      isVisible: () => !disposed && opGen === scopeGen,
      formatError: (err) => catchNotice(err, C.createError).message,
      showInline: (message, err, phase) =>
        setAddError(phase === "write" ? catchNotice(err, C.createError) : copyNotice(message)),
      onFinally: (attempt) => {
        if (attempt.isCurrent() && opGen === scopeGen) setSaving(false);
      },
    });
  };

  const openCustom = () => {
    setCustomDraft(emptyCustomDraft());
    setCommandText("");
    setAddError(undefined);
    setCustomOpen(true);
  };

  const renderSlotRow = (slot: ScannerSlot) => {
    const selected = () => selectedFor(slot);
    const installCheck = () => {
      const id = selected()?.id;
      return id ? installCheckById().get(id) : undefined;
    };
    const missing = () => {
      const scanner = selected()?.scanner;
      return scanner ? scannerMissingBinary(scanner) : false;
    };
    return (
      <div
        class="den-settings-slot-row"
        data-testid={`scanners-slot-${slot}`}
        {...settingAnchor(SCANNER_SLOT_SETTINGS[slot])}
      >
        <div class="den-settings-slot-row__copy">
          <span class="den-settings-pref-label">{settingLabel(SCANNER_SLOT_SETTINGS[slot])}</span>
          <p class="den-settings-hint">{C.slotHint[slot]}</p>
        </div>
        <div class="den-settings-slot-row__value">
          <Show
            when={selected()}
            fallback={
              <span class="den-settings-hint" data-testid={`scanners-empty-${slot}`}>
                {C.slotEmpty}
              </span>
            }
          >
            {(candidate) => (
              <>
                <span
                  class="den-settings-slot-row__name"
                  data-testid={`scanners-selected-${slot}`}
                >
                  {candidate().label}
                </span>
                <Show when={candidate().scanner?.runtime} keyed>
                  {(runtime) => (
                    <span class="den-settings-hint" data-testid={`scanners-runtime-${candidate().id}`}>
                      {C.runtimeSummary(
                        Math.round(runtime.soft_limit_ms / 1000),
                        Math.round(runtime.hard_limit_ms / 1000),
                        runtime.cpu_units,
                        runtime.parallelism,
                      )}
                    </span>
                  )}
                </Show>
                <Show when={missing()}>
                  <span
                    class="den-settings-provider-status"
                    data-configured={false}
                    data-testid={`scanners-needs-binary-${candidate().id}`}
                  >
                    {C.needsBinary}
                  </span>
                </Show>
                <Show when={installCheck()} keyed>
                  {(row) => (
                    <span
                      class="den-settings-provider-status"
                      data-configured={row.ok}
                      data-tip={row.detail}
                      data-testid={`scanners-install-status-${row.scanner_id}`}
                    >
                      {row.ok ? C.installOK : C.installFailed}
                    </span>
                  )}
                </Show>
              </>
            )}
          </Show>
          <DenButton
            variant="secondary"
            compact
            disabled={saving() || !featureEnabled()}
            data-testid={`scanners-change-${slot}`}
            onClick={() => setPickerSlot(slot)}
          >
            {C.changeButton}
          </DenButton>
        </div>
      </div>
    );
  };

  const renderPicker = () => (
    <Show when={pickerSlot()} keyed>
      {(slot) => (
        <ResidentPortal mount={document.body}>
          <div
            class="den-dialog-backdrop den-dialog-backdrop--viewport"
            data-testid="scanners-add-dialog"
            onClick={(e) => {
              if (e.target === e.currentTarget && !saving()) {
                setPickerSlot(undefined);
              }
            }}
          >
            <ChromeDragSurface class="den-dialog-backdrop__chrome-drag" />
            <div
              ref={pickerDialogRef}
              class="den-dialog den-dialog--sheet"
              role="dialog"
              aria-modal="true"
              aria-labelledby="scanners-picker-title"
            >
              <header class="den-dialog__header" {...chromeProps()}>
                <h2 id="scanners-picker-title">
                  {C.chooseFor(scannerSlotLabel(slot))}
                </h2>
              </header>
              <p class="den-dialog__hint">{C.slotPickerIntro}</p>
              <Scrollport
                class="den-dialog__list"
                contentAs="ul"
                contentClass="den-dialog__list-content"
                eager
                data-testid="scanners-add-list"
              >
                <For each={candidatesFor(slot)}>
                  {(candidate) => (
                    <li>
                      <button
                        type="button"
                        class="den-dialog__row"
                        data-testid={`scanners-add-option-${candidate.id}`}
                        aria-current={candidate.current ? "true" : "false"}
                        disabled={
                          saving() || !candidate.installed || candidate.current
                        }
                        onClick={() => void chooseCandidate(slot, candidate)}
                      >
                        <span class="den-settings-slot-option__head">
                          <span class="den-dialog__row-title">
                            {candidate.label}
                          </span>
                          <Show when={candidate.current}>
                            <span class="den-ext-chip den-ext-chip-selected">
                              {C.currentBadge}
                            </span>
                          </Show>
                          <Show when={candidate.builtIn && !candidate.current}>
                            <span class="den-ext-chip den-ext-chip-stock">
                              {C.recommendedBadge}
                            </span>
                          </Show>
                          <Show when={!candidate.installed}>
                            <span class="den-ext-chip den-ext-chip-disabled">
                              {C.installFirst}
                            </span>
                          </Show>
                        </span>
                        <Show when={candidate.description}>
                          <span
                            class="den-settings-slot-option__detail"
                            data-testid={`scanners-detail-${candidate.id}`}
                          >
                            {candidate.description}
                          </span>
                        </Show>
                        <Show
                          when={!candidate.installed && candidate.known?.install}
                        >
                          <span
                            class="den-settings-slot-install"
                            data-testid={`scanners-install-${candidate.id}`}
                          >
                            <code>{candidate.known?.install}</code>
                          </span>
                        </Show>
                      </button>
                      <Show
                        when={
                          candidate.scanner &&
                          !candidate.builtIn &&
                          !candidate.current &&
                          !projectLocal()
                        }
                      >
                        <DenButton
                          variant="link"
                          class="den-settings-provider-remove"
                          disabled={saving()}
                          data-testid={`scanners-delete-${candidate.id}`}
                          onClick={() => void removeScanner(candidate.id)}
                        >
                          {C.deleteButton}
                        </DenButton>
                      </Show>
                    </li>
                  )}
                </For>
                <li class="den-settings-add-dialog__group">{C.customGroup}</li>
                <li>
                  <button
                    type="button"
                    class="den-dialog__row"
                    data-testid="scanners-add-custom"
                    disabled={saving()}
                    onClick={() => openCustom()}
                  >
                    <span class="den-dialog__row-title">{C.customOption}</span>
                  </button>
                </li>
              </Scrollport>
              <footer class="den-settings-add-dialog__footer">
                <DenButton
                  variant="secondary"
                  compact
                  disabled={saving()}
                  data-testid="scanners-add-cancel"
                  onClick={() => setPickerSlot(undefined)}
                >
                  {C.addCancel}
                </DenButton>
              </footer>
            </div>
          </div>
        </ResidentPortal>
      )}
    </Show>
  );

  const renderCustomDialog = () => (
    <Show when={customOpen()}>
      <ResidentPortal mount={document.body}>
        <div
          class="den-dialog-backdrop den-dialog-backdrop--viewport"
          data-testid="scanners-custom-dialog"
          onClick={(e) => {
            if (e.target === e.currentTarget && !saving()) setCustomOpen(false);
          }}
        >
          <ChromeDragSurface class="den-dialog-backdrop__chrome-drag" />
          <div
            ref={customDialogRef}
            class="den-dialog den-dialog--sheet"
            role="dialog"
            aria-modal="true"
            aria-labelledby="scanners-custom-title"
          >
            <header class="den-dialog__header" {...chromeProps()}>
              <h2 id="scanners-custom-title">{C.customTitle}</h2>
            </header>
            <Scrollport
              class="den-settings-add-dialog__body"
              contentClass="den-settings-add-dialog__body-content"
              eager
            >
              <p class="den-dialog__hint">{C.customIntro}</p>
              <DenField label={C.fieldId}>
                <DenInput
                  data-testid="scanners-custom-id"
                  autocomplete="off"
                  value={customDraft().id}
                  onInput={(event) => {
                    const id = event.currentTarget.value;
                    setCustomDraft((draft) => ({ ...draft, id }));
                  }}
                />
              </DenField>
              <p class="den-dialog__hint">{C.fieldIdHint}</p>
              <DenField label={C.fieldCommand}>
                <DenInput
                  data-testid="scanners-custom-command"
                  autocomplete="off"
                  value={commandText()}
                  onInput={(e) => setCommandText(e.currentTarget.value)}
                />
              </DenField>
              <p class="den-dialog__hint">{C.fieldCommandHint}</p>
              <DenField label={C.fieldLabel}>
                <DenInput
                  data-testid="scanners-custom-label"
                  autocomplete="off"
                  value={customDraft().label ?? ""}
                  onInput={(event) => {
                    const label = event.currentTarget.value;
                    setCustomDraft((draft) => ({ ...draft, label }));
                  }}
                />
              </DenField>
              <DenField label={C.fieldSoftLimit}>
                <DenNumberInput
                  data-testid="scanners-custom-soft-limit"
                  min="1"
                  value={customRuntime().soft_limit_sec}
                  onNumber={(n) => n !== null && setCustomDraft({
                    ...customDraft(),
                    runtime: { ...customRuntime(), soft_limit_sec: n },
                  })}
                />
              </DenField>
              <p class="den-dialog__hint">{C.fieldSoftLimitHint}</p>
              <DenField label={C.fieldHardLimit}>
                <DenNumberInput
                  data-testid="scanners-custom-hard-limit"
                  min="0"
                  value={customRuntime().hard_limit_sec}
                  onNumber={(n) => n !== null && setCustomDraft({
                    ...customDraft(),
                    runtime: { ...customRuntime(), hard_limit_sec: n },
                  })}
                />
              </DenField>
              <p class="den-dialog__hint">{C.fieldHardLimitHint}</p>
              <DenField label={C.fieldCPUUnits}>
                <DenNumberInput
                  data-testid="scanners-custom-cpu-units"
                  min="1"
                  max="8"
                  value={customRuntime().cpu_units}
                  onNumber={(n) => n !== null && setCustomDraft({
                    ...customDraft(),
                    runtime: { ...customRuntime(), cpu_units: n },
                  })}
                />
              </DenField>
              <DenField label={C.fieldParallelism}>
                <DenNumberInput
                  data-testid="scanners-custom-parallelism"
                  min="1"
                  max="16"
                  value={customRuntime().parallelism}
                  onNumber={(n) => n !== null && setCustomDraft({
                    ...customDraft(),
                    runtime: { ...customRuntime(), parallelism: n },
                  })}
                />
              </DenField>
              <InlineNotice notice={addError()} testId="scanners-custom-error" />
            </Scrollport>
            <footer class="den-settings-add-dialog__footer">
              <DenButton
                variant="secondary"
                compact
                disabled={saving()}
                data-testid="scanners-custom-cancel"
                onClick={() => setCustomOpen(false)}
              >
                {C.addCancel}
              </DenButton>
              <DenButton
                variant="primary"
                compact
                disabled={saving()}
                data-testid="scanners-custom-submit"
                onClick={() => void submitCustom()}
              >
                {C.customSubmit}
              </DenButton>
            </footer>
          </div>
        </div>
      </ResidentPortal>
    </Show>
  );

  return (
    <div
      class={["den-settings-editor", { "den-settings-editor--project": projectLocal() }]}
      data-testid="scanners-settings-panel"
      data-scope={projectLocal() ? "project" : "global"}
    >
      <SettingsEditorTitle
        icon={<SecurityScannersIcon />}
        scopeBadge={
          projectLocal() ? PROJECT_SETTINGS_OVERLAY_COPY.badge : undefined
        }
      >
        {C.title}
      </SettingsEditorTitle>

      <SettingsScopeLede
        scope={projectLocal() ? "project" : "device"}
        counterpartLabel={props.counterpartLabel}
        onOpenCounterpart={props.onOpenCounterpart}
      >
        <p class="den-settings-hint" data-testid="scanners-product-intro">
          {C.productIntro}
        </p>
      </SettingsScopeLede>

      <div class="den-settings-prefs-band">
        <p
          class="den-settings-hint den-settings-prefs-band__warn"
          data-testid="scanners-threat-banner"
          role="note"
        >
          {C.threatBanner}
        </p>

        <Show when={projectLocal() && scannerQuery.ready()}>
          <div class="den-settings-prefs-band__warn">
            <ProjectSettingsOverrideControl
              settingsPath={PROJECT_SETTINGS_OVERLAY_COPY.settingsPath.scanners}
              enabled={projectOverrideEnabled()}
              disabled={overrideBusy() || loading()}
              followingSummary={followingSummary()}
              onChange={(enabled) => void applyProjectOverride(enabled)}
            />
          </div>
        </Show>

        <ShowLatest when={!projectLocal() && product()}>
          {(cfg) => renderDeviceScannerPreferences(cfg, saving, persistProduct)}
        </ShowLatest>

        <p
          class="den-settings-hint den-settings-prefs-band__warn"
          data-testid="scanners-path-hint"
        >
          {C.pathHint}: <code>{pathHint()}</code>
        </p>
      </div>

      <InlineNotice notice={loadError()} testId="scanners-load-error" />
      <InlineNotice notice={saveError()} testId="scanners-save-error" />
      <Show when={saving()}>
        <span class="sr-only" role="status">
          {C.saving}
        </span>
      </Show>

      <Show when={listVisible() && scannerQuery.value() !== undefined}>
      <SettingsListPanel
        testId="scanners-list-panel"
        chrome={
          <SettingsListChrome
            testId="scanners-list-chrome"
            count={
              <span class="den-settings-pref-label" data-testid="scanners-count">
                {C.jobsHeading}
              </span>
            }
            action={
              <DenButton
                variant="ghost"
                compact
                data-testid="scanners-check-installs"
                disabled={installChecking() || loading()}
                onClick={() => void checkInstalls()}
              >
                {installChecking() ? C.checkingInstalls : C.checkInstalls}
              </DenButton>
            }
          />
        }
      >
        <Show when={scannerQuery.showLoading()}>
          <p class="den-settings-hint">Loading…</p>
        </Show>

        <InlineNotice notice={installCheckError()} testId="scanners-check-installs-error" />

        <div class="den-settings-slot-list" data-testid="scanners-list">
          <For each={SCANNER_SLOTS}>{(slot) => renderSlotRow(slot)}</For>
        </div>
      </SettingsListPanel>
      </Show>

      {renderPicker()}
      {renderCustomDialog()}
    </div>
  );
}
