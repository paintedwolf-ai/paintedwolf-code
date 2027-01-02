import { ShowLatest } from "../../primitives/ShowLatest.tsx";
import { createSurfaceQuery } from "../../../ui/surface-query.ts";
import { PreparedSurface } from "../../primitives/PreparedSurface.tsx";
import { createSettingsWriter } from "../settings-write-error.ts";
import { createEffect, createMemo, createSignal, For, Match, Show, Switch, untrack } from "solid-js";
import type { LycaonClient } from "../../../api/client.ts";
import type {
  ContributionConfigurationProperty,
  ContributionInputField,
  ExtensionConfigurationValue,
} from "../../../api/types.ts";
import { DenButton } from "../../primitives/DenButton.tsx";
import { DenCheckbox } from "../../primitives/DenCheckbox.tsx";
import { DenInput } from "../../primitives/DenInput.tsx";
import { DenNumberInput, fieldNumber } from "../../primitives/DenNumberInput.tsx";
import { DenSelect } from "../../primitives/DenSelect.tsx";
import { EXTENSIONS_SETTINGS_COPY as C } from "../../../settings/extensions/extensions-settings-copy.ts";
import { chromeProps } from "../../../styling/ui-chrome.ts";

type Props = {
  client: LycaonClient;
  expectedRevision: () => string;
  busy: () => boolean;
  onCommitted: () => void;
  onError: (message: string) => void;
};

function parseConfigurationID(id: string): { packId: string; name: string } {
  const cut = id.lastIndexOf(":");
  if (cut <= 0 || cut === id.length - 1) {
    throw new Error(`Invalid configuration property id: ${id}`);
  }
  return { packId: id.slice(0, cut), name: id.slice(cut + 1) };
}

export function ExtensionsConfigurationPanel(props: Props) {
  const writer = createSettingsWriter({
    client: () => props.client,
    showInline: (m) => props.onError(m),
  });
  const [pending, setPending] = createSignal<Record<string, ExtensionConfigurationValue>>({});
  const [acceptedPacks, setAcceptedPacks] = createSignal<
    Record<string, Record<string, ExtensionConfigurationValue>>
  >({});
  const [acceptedPacksRevision, setAcceptedPacksRevision] = createSignal("");
  const [acceptedRevision, setAcceptedRevision] = createSignal("");
  let lastSeenRevision = untrack(() => props.expectedRevision());
  const supersededRevisions = new Set<string>();
  let saveSeq = 0;
  const [saving, setSaving] = createSignal(false);

  const query = createSurfaceQuery({
    name: "extension-configuration",
    source: () => ({ client: props.client, key: "device" }),
    load: async ({ client }) => {
      const revision = untrack(() => currentRevision());
      return {
        frame: await client.getContributions(),
        revision,
      };
    },
  });
  const frame = () => query.value()?.frame;
  const loadedRevision = () => query.value()?.revision ?? "";
  const refetch = query.refresh;

  createEffect(
    () => props.expectedRevision(),
    (rev) => {
      const prevSeen = lastSeenRevision;
      lastSeenRevision = rev;
      const accepted = untrack(() => acceptedRevision());
      const packsRev = untrack(() => acceptedPacksRevision());
      if (accepted && rev === accepted) {
        supersededRevisions.clear();
        setAcceptedRevision("");
        return;
      }
      if ((accepted && supersededRevisions.has(rev)) || (packsRev && rev === packsRev)) {
        return;
      }
      if (rev !== prevSeen) {
        supersededRevisions.clear();
        setAcceptedRevision("");
        setAcceptedPacks({});
        setAcceptedPacksRevision("");
        void refetch().catch(() => undefined);
      }
    },
  );

  const properties = createMemo(() => frame()?.configuration ?? []);

  const byPack = createMemo(() => {
    const groups = new Map<string, ContributionConfigurationProperty[]>();
    for (const property of properties()) {
      const { packId } = parseConfigurationID(property.id);
      const group = groups.get(packId) ?? [];
      group.push(property);
      groups.set(packId, group);
    }
    return [...groups.entries()]
      .map(([packId, rows]) => ({
        packId,
        rows: [...rows].sort((a, b) => a.id.localeCompare(b.id)),
      }))
      .sort((a, b) => a.packId.localeCompare(b.packId));
  });

  const currentRevision = () => {
    const rev = props.expectedRevision();
    const accepted = acceptedRevision();
    if (accepted && supersededRevisions.has(rev)) return accepted;
    return rev;
  };

  const valueOf = (property: ContributionConfigurationProperty): ExtensionConfigurationValue => {
    const staged = pending()[property.id];
    if (staged !== undefined) return staged;
    const { packId, name } = parseConfigurationID(property.id);
    const accepted = acceptedPacks()[packId]?.[name];
    if (accepted !== undefined) return accepted;
    return property.value as ExtensionConfigurationValue;
  };

  const dirty = createMemo(() => Object.keys(pending()).length > 0);

  const stage = (id: string, value: ExtensionConfigurationValue) =>
    setPending((prev) => ({ ...prev, [id]: value }));

  const discard = () => setPending({});

  const save = async () => {
    if (saving()) return;
    setSaving(true);
    const edits = pending();
    const packs = new Map<string, Record<string, ExtensionConfigurationValue>>();
    for (const [id, value] of Object.entries(edits)) {
      const { packId, name } = parseConfigurationID(id);
      const values = packs.get(packId) ?? {};
      values[name] = value;
      packs.set(packId, values);
    }
    try {
      const baseRevision = currentRevision();
      const ownAccepted = acceptedRevision();
      const ownAcceptedPacksRev = acceptedPacksRevision();
      const isForeignToLoaded =
        loadedRevision() !== baseRevision &&
        !(ownAccepted && baseRevision === ownAccepted) &&
        !(ownAcceptedPacksRev && baseRevision === ownAcceptedPacksRev);
      const sourceProperties = isForeignToLoaded
        ? (await props.client.getContributions())?.configuration ?? []
        : properties();
      const accepted = isForeignToLoaded ? {} : acceptedPacks();
      if (isForeignToLoaded) {
        setAcceptedPacks({});
        setAcceptedPacksRevision("");
      }
      const replacements: Record<string, Record<string, ExtensionConfigurationValue>> = {};
      for (const [packId, values] of packs) {
        const existing: Record<string, ExtensionConfigurationValue> = {};
        for (const property of sourceProperties) {
          const id = parseConfigurationID(property.id);
          if (id.packId !== packId) continue;
          if (property.is_default && !(property.id in edits)) continue;
          const acceptedVal = accepted[packId]?.[id.name];
          existing[id.name] = acceptedVal !== undefined
            ? acceptedVal
            : (property.value as ExtensionConfigurationValue);
        }
        replacements[packId] = { ...existing, ...accepted[packId], ...values };
      }
      let committedSeq = 0;
      await writer.run({
        setting: "Extension configuration",
        write: ({ client: c }) =>
          c.updateExtensionConfiguration({
            expected_revision: baseRevision,
            packs: replacements,
          }),
        onSuccess: (response) => {
          const nextRevision = response?.view?.revision?.trim() ?? "";
          const seenRevision = untrack(() => props.expectedRevision());
          // The catalog already shows a change made after this save; its values win.
          const catalogMovedOn = nextRevision !== "" &&
            seenRevision !== nextRevision &&
            seenRevision !== baseRevision &&
            !supersededRevisions.has(seenRevision);
          if (catalogMovedOn) {
            supersededRevisions.clear();
            setAcceptedRevision("");
            setAcceptedPacksRevision("");
          } else if (nextRevision && nextRevision !== baseRevision) {
            if (untrack(() => props.expectedRevision()) === nextRevision) {
              supersededRevisions.clear();
              setAcceptedRevision("");
            } else {
              supersededRevisions.add(baseRevision);
              setAcceptedRevision(nextRevision);
            }
            setAcceptedPacksRevision(nextRevision);
          }
          committedSeq = ++saveSeq;
          setAcceptedPacks((prev) => (catalogMovedOn ? {} : { ...prev, ...replacements }));
          setPending((current) => Object.fromEntries(Object.entries(current).filter(([id, value]) =>
            !(id in edits) || JSON.stringify(value) !== JSON.stringify(edits[id]))));
          props.onCommitted();
          if (writer.isMounted()) setSaving(false);
        },
        reload: async () => {
          const refreshed = await refetch();
          if (refreshed !== undefined && saveSeq === committedSeq) {
            setAcceptedPacks({});
            setAcceptedPacksRevision("");
          }
        },
        onFinally: () => {
          if (writer.isMounted()) setSaving(false);
        },
      });
    } catch (err) {
      if (writer.isMounted()) {
        props.onError(err instanceof Error ? err.message : String(err));
        setSaving(false);
      }
    }
  };

  return (
    <PreparedSurface name="extension-configuration" ready={query.ready}>
    <div data-testid="extensions-configuration">
      <Show when={query.error()}>{(error) => <p role="alert" class="den-settings-warn">{error()}</p>}</Show>
      <Show
        when={properties().length > 0}
        fallback={
          <Show when={query.value() !== undefined && !query.error()}><div class="den-ext-empty" data-testid="extensions-configuration-empty">
            <p class="den-ext-empty__title">{C.configurationEmptyTitle}</p>
            <p class="den-ext-empty__hint">{C.configurationEmptyHint}</p>
          </div></Show>
        }
      >
        <For each={byPack().map((group) => group.packId)}>
          {(packId) => (
            <section class="den-settings-pref-group" data-testid={`extensions-configuration-pack-${packId}`}>
              <h3 class="den-settings-pref-group-title" {...chromeProps()}>{packId}</h3>
              <For each={byPack().find((group) => group.packId === packId)?.rows.map((property) => property.id) ?? []}>
                {(id) => <ShowLatest when={properties().find((property) => property.id === id)}>
                  {(property) => (
                    <div class="den-settings-pref-row">
                      <div class="den-settings-pref-copy">
                        <span class="den-settings-pref-label">{parseConfigurationID(id).name}</span>
                        <p class="den-settings-hint">{property().description}</p>
                      </div>
                      <div class="den-settings-subsection">
                        <ConfigurationControl property={property()} value={valueOf(property())}
                          disabled={props.busy()} onChange={(value) => stage(id, value)} />
                      </div>
                    </div>
                  )}
                </ShowLatest>}
              </For>
            </section>
          )}
        </For>
        <Show when={dirty()}>
          <div
            class="den-settings-subsection"
            data-testid="extensions-configuration-actions"
          >
            <DenButton
              variant="primary"
              compact
              disabled={props.busy() || saving()}
              data-testid="extensions-configuration-save"
              onClick={() => void save()}
            >
              {C.configurationSave}
            </DenButton>
            <DenButton
              variant="ghost"
              compact
              disabled={props.busy() || saving()}
              data-testid="extensions-configuration-discard"
              onClick={discard}
            >
              {C.configurationDiscard}
            </DenButton>
          </div>
        </Show>
      </Show>
    </div>
    </PreparedSurface>
  );
}

type ConfigurationWidget = "checkbox" | "select" | "number" | "text" | "list";

// Configuration properties use the contribution property types the input fields declare.
const CONFIGURATION_WIDGET = {
  boolean: "checkbox",
  enum: "select",
  number: "number",
  string: "text",
  project_path: "text",
  string_list: "list",
} as const satisfies Record<ContributionInputField["type"], ConfigurationWidget>;

function configurationWidget(type: string): ConfigurationWidget | "unsupported" {
  return Object.hasOwn(CONFIGURATION_WIDGET, type)
    ? CONFIGURATION_WIDGET[type as ContributionInputField["type"]]
    : "unsupported";
}

function ConfigurationControl(props: {
  property: ContributionConfigurationProperty;
  value: ExtensionConfigurationValue;
  disabled: boolean;
  onChange: (value: ExtensionConfigurationValue) => void;
}) {
  const testId = () => `extensions-configuration-input-${props.property.id}`;
  const widget = () => configurationWidget(props.property.type);
  // A plain accessor: the number field reads its value while attaching its ref,
  // where a compiled conditional memo may not be created.
  const numberText = () => (typeof props.value === "number" ? String(props.value) : "");
  return (
    <Switch>
      <Match when={widget() === "checkbox"}>
        <DenCheckbox
          data-testid={testId()}
          aria-label={props.property.id}
          checked={props.value === true}
          disabled={props.disabled}
          onChange={(e) => props.onChange(e.currentTarget.checked)}
        />
      </Match>
      <Match when={widget() === "select"}>
        <DenSelect
          data-testid={testId()}
          aria-label={props.property.id}
          value={typeof props.value === "string" ? props.value : ""}
          disabled={props.disabled}
          options={(props.property.enum ?? []).map((option) => ({
            value: option,
            label: option,
          }))}
          onValueChange={props.onChange}
        />
      </Match>
      <Match when={widget() === "number"}>
        <DenNumberInput
          data-testid={testId()}
          aria-label={props.property.id}
          value={numberText()}
          min={props.property.min}
          max={props.property.max}
          disabled={props.disabled}
          onChange={(e) => {
            const next = fieldNumber(e.currentTarget);
            if (next != null) props.onChange(next);
          }}
        />
      </Match>
      <Match when={widget() === "text" || widget() === "list"}>
        <DenInput
          data-testid={testId()}
          aria-label={props.property.id}
          value={configurationText(props.value)}
          disabled={props.disabled}
          placeholder={widget() === "list" ? C.configurationListPlaceholder : undefined}
          onChange={(e) =>
            props.onChange(
              widget() === "list"
                ? splitList(e.currentTarget.value)
                : e.currentTarget.value,
            )
          }
        />
      </Match>
      <Match when={widget() === "unsupported"}>
        <span data-testid={testId()} class="den-settings-hint">{C.configurationUnsupported}</span>
      </Match>
    </Switch>
  );
}

function configurationText(value: ExtensionConfigurationValue): string {
  if (Array.isArray(value)) return value.join(", ");
  return typeof value === "string" ? value : "";
}

function splitList(raw: string): string[] {
  return raw
    .split(",")
    .map((entry) => entry.trim())
    .filter((entry) => entry !== "");
}
