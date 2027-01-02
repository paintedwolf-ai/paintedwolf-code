import { flush } from "solid-js";
import { createSignal, Show } from "solid-js";
import { SurfaceDeck } from "../../primitives/SurfaceDeck.tsx";
import { stubClient } from "../../../test/client-fixture.ts";
import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import type { LycaonClient } from "../../../api/client.ts";
import type {
  ContributionConfigurationProperty,
  ContributionFrameResponse,
} from "../../../api/types.ts";
import { ExtensionsConfigurationPanel } from "./ExtensionsConfigurationPanel.tsx";

function property(
  over: Partial<ContributionConfigurationProperty> &
    Pick<ContributionConfigurationProperty, "id">,
): ContributionConfigurationProperty {
  return {
    type: "boolean",
    description: "D.",
    scope: ["device"],
    is_default: true,
    ...over,
  } as ContributionConfigurationProperty;
}

function frameWith(
  properties: ContributionConfigurationProperty[],
): ContributionFrameResponse {
  return {
    frame_revision: "rev-1",
    commands: [],
    menus: [],
    keybindings: [],
    binding_defaults: [],
    editor_actions: [],
    configuration: properties,
    requirements: [],
    search_sources: [],
    operations: [],
    themes: [],
    notes: [],
  };
}

type SetConfiguration = (
  req: {
    expected_revision: string;
    packs: Record<string, Record<string, unknown>>;
  },
  target: { scope: "device" | "project"; projectId?: string },
) => Promise<{ revision: string }>;

function clientWith(
  frame: ContributionFrameResponse,
  setConfiguration: ReturnType<typeof vi.fn<SetConfiguration>> = vi.fn<SetConfiguration>(
    async () => ({ revision: "rev-next" }),
  ),
): { client: LycaonClient; setConfiguration: typeof setConfiguration } {
  const client = stubClient({
    getContributions: vi.fn(async () => frame),
    updateExtensionConfiguration: setConfiguration,
  });
  return { client, setConfiguration };
}

function mount(
  client: LycaonClient,
  over: Partial<Parameters<typeof ExtensionsConfigurationPanel>[0]> = {},
) {
  return render(() => (
    <ExtensionsConfigurationPanel
      client={client}
      expectedRevision={() => "rev-token"}
      busy={() => false}
      onCommitted={() => {}}
      onError={() => {}}
      {...over}
    />
  ));
}

describe("ExtensionsConfigurationPanel", () => {
  it("costs no request until its tab is shown", async () => {
    const { client } = clientWith(frameWith([]));
    const [tab, setTab] = createSignal("about");
    render(() => <SurfaceDeck active={tab()}>{(section) => <Show when={section === "settings"} fallback={<p>About extensions</p>}>
        <ExtensionsConfigurationPanel client={client} expectedRevision={() => "rev-token"}
          busy={() => false} onCommitted={() => {}} onError={() => {}} />
      </Show>}</SurfaceDeck>);
    expect(client.getContributions).not.toHaveBeenCalled();
    setTab("settings");
    await waitFor(() => expect(client.getContributions).toHaveBeenCalledOnce());
  });

  it("loads the device contribution frame", async () => {
    const { client } = clientWith(frameWith([]));
    mount(client);
    await waitFor(() =>
      expect(client.getContributions).toHaveBeenCalledWith(),
    );
  });

  it("renders the value in force with a control typed by the declaration", async () => {
    const { client } = clientWith(
      frameWith([
        property({ id: "acme/a:verbose", value: true, is_default: false }),
        property({
          id: "acme/a:depth",
          type: "enum",
          enum: ["quick", "deep"],
          value: "deep",
        }),
      ]),
    );
    mount(client);
    const toggle = await screen.findByTestId(
      "extensions-configuration-input-acme/a:verbose",
    );
    expect((toggle as HTMLInputElement).checked).toBe(true);
    const select = screen.getByTestId("extensions-configuration-input-acme/a:depth");
    expect(select.textContent).toContain("deep");
  });

  it("gives every declared property type a control and refuses to edit an unknown type", async () => {
    const declared = [
      { type: "boolean", value: true },
      { type: "string", value: "s" },
      { type: "number", value: 1 },
      { type: "enum", value: "a", enum: ["a"] },
      { type: "string_list", value: ["x"] },
      { type: "project_path", value: "p" },
    ] as const;
    const { client } = clientWith(
      frameWith([
        ...declared.map((fields, index) => property({ id: `acme/a:declared-${index}`, ...fields } as Parameters<typeof property>[0])),
        property({ id: "acme/a:future", type: "future_type", value: "v" }),
      ]),
    );
    mount(client);
    const unknown = await screen.findByTestId("extensions-configuration-input-acme/a:future");
    expect(unknown.tagName).toBe("SPAN");
    declared.forEach((_, index) => {
      expect(screen.getByTestId(`extensions-configuration-input-acme/a:declared-${index}`).tagName).not.toBe("SPAN");
    });
  });

  it("saves every declaring pack in one atomic device transaction", async () => {
    const setConfiguration = vi.fn<SetConfiguration>(async () => ({
      revision: "rev-next",
    }));
    const { client } = clientWith(
      frameWith([
        property({ id: "acme/a:one", value: false }),
        property({ id: "other/b:two", value: false }),
      ]),
      setConfiguration,
    );
    const onCommitted = vi.fn();
    mount(client, { onCommitted });

    const first = (await screen.findByTestId(
      "extensions-configuration-input-acme/a:one",
    )) as HTMLInputElement;
    first.click();
    flush();
    const second = screen.getByTestId(
      "extensions-configuration-input-other/b:two",
    ) as HTMLInputElement;
    second.click();
    flush();
    screen.getByTestId("extensions-configuration-save").click();
    flush();

    await waitFor(() => expect(onCommitted).toHaveBeenCalled());
    expect(setConfiguration).toHaveBeenCalledTimes(1);
    expect(setConfiguration).toHaveBeenCalledWith(
      {
        expected_revision: "rev-token",
        packs: {
          "acme/a": { one: true },
          "other/b": { two: true },
        },
      },
    );
  });

  it("keeps edits made while an earlier save is in flight", async () => {
    let finish!: (value: { revision: string }) => void;
    const setConfiguration = vi.fn<SetConfiguration>(() => new Promise((resolve) => { finish = resolve; }));
    const { client } = clientWith(frameWith([property({ id: "acme/a:one", value: false })]), setConfiguration);
    mount(client);
    const input = await screen.findByTestId("extensions-configuration-input-acme/a:one") as HTMLInputElement;
    input.click();
    flush();
    screen.getByTestId("extensions-configuration-save").click();
    flush();
    input.click();
    flush();
    finish({ revision: "rev-next" });
    await waitFor(() => expect((screen.getByTestId("extensions-configuration-save") as HTMLButtonElement).disabled).toBe(false));
    expect((screen.getByTestId("extensions-configuration-input-acme/a:one") as HTMLInputElement).checked).toBe(false);
    screen.getByTestId("extensions-configuration-save").click();
    flush();
    expect(setConfiguration).toHaveBeenLastCalledWith({ expected_revision: "rev-token", packs: { "acme/a": { one: false } } });
    finish({ revision: "rev-final" });
  });

  it("discards staged edits without writing", async () => {
    const setConfiguration = vi.fn<SetConfiguration>(async () => ({
      revision: "rev-next",
    }));
    const { client } = clientWith(
      frameWith([property({ id: "acme/a:one", value: false })]),
      setConfiguration,
    );
    mount(client);
    const input = (await screen.findByTestId(
      "extensions-configuration-input-acme/a:one",
    )) as HTMLInputElement;
    input.click();
    flush();
    screen.getByTestId("extensions-configuration-discard").click();
    flush();
    await waitFor(() =>
      expect(
        screen.queryByTestId("extensions-configuration-actions"),
      ).toBeNull(),
    );
    expect(setConfiguration).not.toHaveBeenCalled();
  });

  function createHostDouble() {
    let revision = 1;
    const stored: Record<string, Record<string, unknown>> = {};
    const currentRevision = () => `rev-${revision}`;
    const snapshotFrame = () => {
      const pack = stored["acme/a"] ?? {};
      return frameWith([
        property({
          id: "acme/a:one",
          value: "one" in pack ? (pack.one as boolean) : false,
          is_default: !("one" in pack),
        }),
        property({
          id: "acme/a:two",
          value: "two" in pack ? (pack.two as boolean) : false,
          is_default: !("two" in pack),
        }),
      ]);
    };
    const updateExtensionConfiguration = vi.fn(
      async (req: {
        expected_revision: string;
        packs: Record<string, Record<string, unknown>>;
      }) => {
        if (req.expected_revision !== currentRevision()) {
          throw new Error(
            `revision mismatch: got ${req.expected_revision}, want ${currentRevision()}`,
          );
        }
        for (const [packId, values] of Object.entries(req.packs)) {
          stored[packId] = { ...values };
        }
        revision += 1;
        return { view: { revision: currentRevision() } };
      },
    );
    return { currentRevision, snapshotFrame, stored, updateExtensionConfiguration };
  }

  it("keeps an earlier saved setting when the contributions read is held back", async () => {
    const host = createHostDouble();
    const [catalogRevision, setCatalogRevision] = createSignal(host.currentRevision());
    let releaseRead: ((frame: ContributionFrameResponse) => void) | undefined;
    let reads = 0;
    const client = stubClient({
      getContributions: vi.fn(async () => {
        reads += 1;
        if (reads === 1) return host.snapshotFrame();
        return new Promise<ContributionFrameResponse>((resolve) => {
          releaseRead = resolve;
        });
      }),
      updateExtensionConfiguration: host.updateExtensionConfiguration,
    });
    const onError = vi.fn();
    mount(client, {
      expectedRevision: catalogRevision,
      onCommitted: () => setCatalogRevision(host.currentRevision()),
      onError,
    });

    const first = (await screen.findByTestId(
      "extensions-configuration-input-acme/a:one",
    )) as HTMLInputElement;
    first.click();
    flush();
    screen.getByTestId("extensions-configuration-save").click();
    flush();

    await waitFor(() => expect(host.updateExtensionConfiguration).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(catalogRevision()).toBe("rev-2"));
    expect(releaseRead).toBeDefined();

    const second = screen.getByTestId(
      "extensions-configuration-input-acme/a:two",
    ) as HTMLInputElement;
    second.click();
    flush();
    screen.getByTestId("extensions-configuration-save").click();
    flush();

    await waitFor(() => expect(host.updateExtensionConfiguration).toHaveBeenCalledTimes(2));
    expect(onError).not.toHaveBeenCalled();
    expect(host.stored["acme/a"]).toEqual({ one: true, two: true });
    releaseRead?.(host.snapshotFrame());
  });

  it("keeps an earlier saved setting when the catalog revision read is held back", async () => {
    const host = createHostDouble();
    const [catalogRevision] = createSignal(host.currentRevision());
    const client = stubClient({
      getContributions: vi.fn(async () => host.snapshotFrame()),
      updateExtensionConfiguration: host.updateExtensionConfiguration,
    });
    const onError = vi.fn();
    mount(client, {
      expectedRevision: catalogRevision,
      onCommitted: () => {},
      onError,
    });

    const first = (await screen.findByTestId(
      "extensions-configuration-input-acme/a:one",
    )) as HTMLInputElement;
    first.click();
    flush();
    screen.getByTestId("extensions-configuration-save").click();
    flush();

    await waitFor(() => expect(host.updateExtensionConfiguration).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(client.getContributions).toHaveBeenCalledTimes(2));
    expect(catalogRevision()).toBe("rev-1");

    const second = screen.getByTestId(
      "extensions-configuration-input-acme/a:two",
    ) as HTMLInputElement;
    second.click();
    flush();
    screen.getByTestId("extensions-configuration-save").click();
    flush();

    await waitFor(() => expect(host.updateExtensionConfiguration).toHaveBeenCalledTimes(2));
    expect(onError).not.toHaveBeenCalled();
    expect(host.stored["acme/a"]).toEqual({ one: true, two: true });
  });

  it("keeps an earlier saved setting when the post-save contributions read fails", async () => {
    const host = createHostDouble();
    const [catalogRevision, setCatalogRevision] = createSignal(host.currentRevision());
    let reads = 0;
    const client = stubClient({
      getContributions: vi.fn(async () => {
        reads += 1;
        if (reads === 1) return host.snapshotFrame();
        throw new Error("contributions unavailable");
      }),
      updateExtensionConfiguration: host.updateExtensionConfiguration,
    });
    const onError = vi.fn();
    mount(client, {
      expectedRevision: catalogRevision,
      onCommitted: () => setCatalogRevision(host.currentRevision()),
      onError,
    });

    const first = (await screen.findByTestId(
      "extensions-configuration-input-acme/a:one",
    )) as HTMLInputElement;
    first.click();
    flush();
    screen.getByTestId("extensions-configuration-save").click();
    flush();

    await waitFor(() => expect(host.updateExtensionConfiguration).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(client.getContributions).toHaveBeenCalledTimes(2));
    await screen.findByRole("alert");

    const second = screen.getByTestId(
      "extensions-configuration-input-acme/a:two",
    ) as HTMLInputElement;
    second.click();
    flush();
    screen.getByTestId("extensions-configuration-save").click();
    flush();

    await waitFor(() => expect(host.updateExtensionConfiguration).toHaveBeenCalledTimes(2));
    expect(onError).not.toHaveBeenCalled();
    expect(host.stored["acme/a"]).toEqual({ one: true, two: true });
  });

  it("forgets superseded content-hash revisions once the catalog reports the accepted revision", async () => {
    const stored: Record<string, Record<string, unknown>> = {};
    const contentRevision = () => {
      const pack = stored["acme/a"] ?? {};
      const one = pack.one === true ? "1" : "0";
      const two = pack.two === true ? "1" : "0";
      return `hash-${one}-${two}`;
    };
    const snapshotFrame = () => {
      const pack = stored["acme/a"] ?? {};
      return frameWith([
        property({
          id: "acme/a:one",
          value: "one" in pack ? (pack.one as boolean) : false,
          is_default: !("one" in pack),
        }),
        property({
          id: "acme/a:two",
          value: "two" in pack ? (pack.two as boolean) : false,
          is_default: !("two" in pack),
        }),
      ]);
    };
    const updateExtensionConfiguration = vi.fn(
      async (req: {
        expected_revision: string;
        packs: Record<string, Record<string, unknown>>;
      }) => {
        if (req.expected_revision !== contentRevision()) {
          throw new Error(
            `revision mismatch: got ${req.expected_revision}, want ${contentRevision()}`,
          );
        }
        for (const [packId, values] of Object.entries(req.packs)) {
          stored[packId] = { ...values };
        }
        return { view: { revision: contentRevision() } };
      },
    );
    const [catalogRevision, setCatalogRevision] = createSignal(contentRevision());
    const client = stubClient({
      getContributions: vi.fn(async () => snapshotFrame()),
      updateExtensionConfiguration,
    });
    const onError = vi.fn();
    mount(client, {
      expectedRevision: catalogRevision,
      onCommitted: () => setCatalogRevision(contentRevision()),
      onError,
    });

    const first = (await screen.findByTestId(
      "extensions-configuration-input-acme/a:one",
    )) as HTMLInputElement;
    // 1. Switch on (hash-0-0 -> hash-1-0)
    first.click();
    flush();
    screen.getByTestId("extensions-configuration-save").click();
    flush();
    await waitFor(() => expect(catalogRevision()).toBe("hash-1-0"));

    // 2. Switch off (hash-1-0 -> hash-0-0)
    first.click();
    flush();
    screen.getByTestId("extensions-configuration-save").click();
    flush();
    await waitFor(() => expect(catalogRevision()).toBe("hash-0-0"));

    // 3. Another window switches on (host + catalog return to hash-1-0)
    stored["acme/a"] = { one: true };
    setCatalogRevision(contentRevision());
    flush();
    expect(catalogRevision()).toBe("hash-1-0");

    // 4. Next save in this panel must send hash-1-0 and succeed
    const second = screen.getByTestId(
      "extensions-configuration-input-acme/a:two",
    ) as HTMLInputElement;
    second.click();
    flush();
    screen.getByTestId("extensions-configuration-save").click();
    flush();

    await waitFor(() => expect(catalogRevision()).toBe("hash-1-1"));
    expect(onError).not.toHaveBeenCalled();
    expect(updateExtensionConfiguration).toHaveBeenCalledTimes(3);
    expect(updateExtensionConfiguration).toHaveBeenLastCalledWith({
      expected_revision: "hash-1-0",
      packs: { "acme/a": { one: true, two: true } },
    });
  });

  it("forgets accepted revision when the catalog jumps to an external revision before returning to the original", async () => {
    let currentRev = "A";
    const updateExtensionConfiguration = vi.fn(
      async (req: {
        expected_revision: string;
        packs: Record<string, Record<string, unknown>>;
      }) => {
        if (req.expected_revision !== currentRev) {
          throw new Error(
            `revision mismatch: got ${req.expected_revision}, want ${currentRev}`,
          );
        }
        currentRev = currentRev === "A" && updateExtensionConfiguration.mock.calls.length === 1 ? "B" : "D";
        return { view: { revision: currentRev } };
      },
    );
    const [catalogRevision, setCatalogRevision] = createSignal("A");
    const client = stubClient({
      getContributions: vi.fn(async () =>
        frameWith([
          property({ id: "acme/a:one", value: false, is_default: true }),
          property({ id: "acme/a:two", value: false, is_default: true }),
        ]),
      ),
      updateExtensionConfiguration,
    });
    const onError = vi.fn();
    mount(client, {
      expectedRevision: catalogRevision,
      onCommitted: () => {},
      onError,
    });

    const first = (await screen.findByTestId(
      "extensions-configuration-input-acme/a:one",
    )) as HTMLInputElement;
    // 1. Own save moves host from A -> B while catalog has not yet refreshed.
    first.click();
    flush();
    screen.getByTestId("extensions-configuration-save").click();
    flush();
    await waitFor(() => expect(updateExtensionConfiguration).toHaveBeenCalledTimes(1));

    // 2. Another window saves, so catalog jumps from A straight to C (skipping B).
    currentRev = "C";
    setCatalogRevision("C");
    flush();

    // 3. Content later returns to A, and catalog reports A.
    currentRev = "A";
    setCatalogRevision("A");
    flush();

    // 4. Next save must send expected_revision "A" (not stale "B") and succeed.
    const second = screen.getByTestId(
      "extensions-configuration-input-acme/a:two",
    ) as HTMLInputElement;
    second.click();
    flush();
    screen.getByTestId("extensions-configuration-save").click();
    flush();

    await waitFor(() => expect(updateExtensionConfiguration).toHaveBeenCalledTimes(2));
    expect(onError).not.toHaveBeenCalled();
    expect(updateExtensionConfiguration).toHaveBeenLastCalledWith({
      expected_revision: "A",
      packs: { "acme/a": { two: true } },
    });
  });

  it("reloads and shows a foreign revision arriving while the panel is open", async () => {
    let remoteOne = false;
    const [catalogRevision, setCatalogRevision] = createSignal("rev-1");
    const getContributions = vi.fn(async () =>
      frameWith([
        property({ id: "acme/a:one", value: remoteOne, is_default: !remoteOne }),
      ]),
    );
    const client = stubClient({ getContributions });
    mount(client, {
      expectedRevision: catalogRevision,
      onCommitted: () => {},
      onError: vi.fn(),
    });

    const checkbox = (await screen.findByTestId(
      "extensions-configuration-input-acme/a:one",
    )) as HTMLInputElement;
    expect(checkbox.checked).toBe(false);

    // Another window saves one=true and advances the catalog to a foreign revision.
    remoteOne = true;
    setCatalogRevision("rev-2");
    flush();

    await waitFor(() =>
      expect(
        (screen.getByTestId("extensions-configuration-input-acme/a:one") as HTMLInputElement)
          .checked,
      ).toBe(true),
    );
    expect(getContributions).toHaveBeenCalledTimes(2);
  });

  it("reloads and shows a foreign revision after an earlier own post-save reload failed", async () => {
    let remoteOne = false;
    let calls = 0;
    const [catalogRevision, setCatalogRevision] = createSignal("rev-1");
    const getContributions = vi.fn(async () => {
      calls++;
      if (calls === 2) {
        throw new Error("transient post-save reload failure");
      }
      return frameWith([
        property({ id: "acme/a:one", value: remoteOne, is_default: !remoteOne }),
      ]);
    });
    const updateExtensionConfiguration = vi.fn(async () => {
      remoteOne = true;
      return { view: { revision: "rev-2" } };
    });
    const client = stubClient({ getContributions, updateExtensionConfiguration });
    mount(client, {
      expectedRevision: catalogRevision,
      onCommitted: () => {},
      onError: vi.fn(),
    });

    const checkbox = (await screen.findByTestId(
      "extensions-configuration-input-acme/a:one",
    )) as HTMLInputElement;
    checkbox.click();
    flush();
    screen.getByTestId("extensions-configuration-save").click();
    flush();

    await waitFor(() => expect(updateExtensionConfiguration).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(getContributions).toHaveBeenCalledTimes(2));
    // Own catalog catch-up to rev-2 must keep accepted value (true) without reloading.
    setCatalogRevision("rev-2");
    flush();
    expect(
      (screen.getByTestId("extensions-configuration-input-acme/a:one") as HTMLInputElement)
        .checked,
    ).toBe(true);

    // A foreign window now reverts one=false at rev-3: panel must reload and show false.
    remoteOne = false;
    setCatalogRevision("rev-3");
    flush();

    await waitFor(() => expect(getContributions).toHaveBeenCalledTimes(3));
    await waitFor(() =>
      expect(
        (screen.getByTestId("extensions-configuration-input-acme/a:one") as HTMLInputElement)
          .checked,
      ).toBe(false),
    );
    expect(getContributions).toHaveBeenCalledTimes(3);
  });

  it("reloads and clears our saved value when another window undoes our save back to the original content revision", async () => {
    let remoteOne = false;
    const [catalogRevision, setCatalogRevision] = createSignal("A");
    const getContributions = vi.fn(async () =>
      frameWith([
        property({ id: "acme/a:one", value: remoteOne, is_default: !remoteOne }),
      ]),
    );
    const updateExtensionConfiguration = vi.fn(async () => {
      remoteOne = true;
      return { view: { revision: "B" } };
    });
    const client = stubClient({ getContributions, updateExtensionConfiguration });
    mount(client, {
      expectedRevision: catalogRevision,
      onCommitted: () => setCatalogRevision("B"),
      onError: vi.fn(),
    });

    const checkbox = (await screen.findByTestId(
      "extensions-configuration-input-acme/a:one",
    )) as HTMLInputElement;
    expect(checkbox.checked).toBe(false);

    checkbox.click();
    flush();
    screen.getByTestId("extensions-configuration-save").click();
    flush();

    await waitFor(() => expect(updateExtensionConfiguration).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(catalogRevision()).toBe("B"));
    await waitFor(() => expect(getContributions).toHaveBeenCalledTimes(2));
    expect(
      (screen.getByTestId("extensions-configuration-input-acme/a:one") as HTMLInputElement)
        .checked,
    ).toBe(true);

    // Another window undoes our save, returning the content-hashed revision to A.
    remoteOne = false;
    setCatalogRevision("A");
    flush();

    await waitFor(() => expect(getContributions).toHaveBeenCalledTimes(3));
    await waitFor(() =>
      expect(
        (screen.getByTestId("extensions-configuration-input-acme/a:one") as HTMLInputElement)
          .checked,
      ).toBe(false),
    );
    expect(getContributions).toHaveBeenCalledTimes(3);
  });

  it("clears accepted revision when catalog already reports it before save resolves, so returning to the original revision succeeds", async () => {
    let currentRev = "A";
    let remoteOne = false;
    let resolveSave!: (value: { view: { revision: string } }) => void;
    const [catalogRevision, setCatalogRevision] = createSignal("A");
    const getContributions = vi.fn(async () =>
      frameWith([
        property({ id: "acme/a:one", value: remoteOne, is_default: !remoteOne }),
        property({ id: "acme/a:two", value: false, is_default: true }),
      ]),
    );
    const updateExtensionConfiguration = vi.fn(
      async (req: {
        expected_revision: string;
        packs: Record<string, Record<string, unknown>>;
      }) => {
        if (req.expected_revision !== currentRev) {
          throw new Error(
            `revision mismatch: got ${req.expected_revision}, want ${currentRev}`,
          );
        }
        if (updateExtensionConfiguration.mock.calls.length === 1) {
          return new Promise<{ view: { revision: string } }>((resolve) => {
            resolveSave = resolve;
          });
        }
        currentRev = "C";
        return { view: { revision: currentRev } };
      },
    );
    const client = stubClient({ getContributions, updateExtensionConfiguration });
    const onError = vi.fn();
    mount(client, {
      expectedRevision: catalogRevision,
      onCommitted: () => {},
      onError,
    });

    const first = (await screen.findByTestId(
      "extensions-configuration-input-acme/a:one",
    )) as HTMLInputElement;
    first.click();
    flush();
    screen.getByTestId("extensions-configuration-save").click();
    flush();

    await waitFor(() => expect(updateExtensionConfiguration).toHaveBeenCalledTimes(1));

    // Catalog reports B before our save response arrives.
    remoteOne = true;
    currentRev = "B";
    setCatalogRevision("B");
    flush();

    // Now the save response arrives with revision B.
    resolveSave({ view: { revision: "B" } });
    await waitFor(() =>
      expect(screen.queryByTestId("extensions-configuration-actions")).toBeNull(),
    );

    // Another window undoes our save back to A.
    remoteOne = false;
    currentRev = "A";
    setCatalogRevision("A");
    flush();

    await waitFor(() =>
      expect(
        (screen.getByTestId("extensions-configuration-input-acme/a:one") as HTMLInputElement)
          .checked,
      ).toBe(false),
    );

    // Next save must use revision A (not stale B) and succeed.
    const second = screen.getByTestId(
      "extensions-configuration-input-acme/a:two",
    ) as HTMLInputElement;
    second.click();
    flush();
    screen.getByTestId("extensions-configuration-save").click();
    flush();

    await waitFor(() => expect(updateExtensionConfiguration).toHaveBeenCalledTimes(2));
    expect(onError).not.toHaveBeenCalled();
    expect(updateExtensionConfiguration).toHaveBeenLastCalledWith({
      expected_revision: "A",
      packs: { "acme/a": { two: true } },
    });
  });

  it("does not write our undone value back when the next save starts before the reload answers", async () => {
    let remoteOne = false;
    let holdReads = false;
    const [catalogRevision, setCatalogRevision] = createSignal("A");
    const read = () => frameWith([
      property({ id: "acme/a:one", value: remoteOne, is_default: false }),
      property({ id: "acme/a:two", value: false, is_default: false }),
    ]);
    const held: Array<() => void> = [];
    const getContributions = vi.fn(() => holdReads
      ? new Promise<ContributionFrameResponse>((resolve) => { held.push(() => resolve(read())); })
      : Promise.resolve(read()));
    const updateExtensionConfiguration = vi.fn(async () => {
      if (updateExtensionConfiguration.mock.calls.length > 1) return { view: { revision: "C" } };
      remoteOne = true;
      return { view: { revision: "B" } };
    });
    mount(stubClient({ getContributions, updateExtensionConfiguration }), {
      expectedRevision: catalogRevision,
      onCommitted: () => { if (catalogRevision() === "A") setCatalogRevision("B"); },
      onError: vi.fn(),
    });
    (await screen.findByTestId("extensions-configuration-input-acme/a:one")).click();
    flush();
    screen.getByTestId("extensions-configuration-save").click();
    flush();
    await waitFor(() => expect(getContributions).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(screen.queryByTestId("extensions-configuration-save")).toBeNull());

    // Another window undoes the save; the reload for it has not answered yet.
    remoteOne = false;
    holdReads = true;
    setCatalogRevision("A");
    flush();
    await waitFor(() => expect(getContributions).toHaveBeenCalledTimes(3));
    screen.getByTestId("extensions-configuration-input-acme/a:two").click();
    flush();
    screen.getByTestId("extensions-configuration-save").click();
    flush();
    await waitFor(() => {
      held.forEach((release) => release());
      expect(updateExtensionConfiguration).toHaveBeenCalledTimes(2);
    });
    expect(updateExtensionConfiguration).toHaveBeenLastCalledWith({
      expected_revision: "A",
      packs: { "acme/a": { one: false, two: true } },
    });
  });

  it("keeps a newer outside value when our own save answers after it", async () => {
    let remote = "initial";
    let answerSave!: (value: { view: { revision: string } }) => void;
    const [catalogRevision, setCatalogRevision] = createSignal("A");
    const getContributions = vi.fn(async () => frameWith([
      property({ id: "acme/a:name", type: "string", value: remote, is_default: false }),
    ]));
    const updateExtensionConfiguration = vi.fn(
      () => new Promise<{ view: { revision: string } }>((resolve) => { answerSave = resolve; }),
    );
    mount(stubClient({ getContributions, updateExtensionConfiguration }), {
      expectedRevision: catalogRevision,
      onCommitted: vi.fn(),
      onError: vi.fn(),
    });
    const input = () =>
      screen.getByTestId("extensions-configuration-input-acme/a:name") as HTMLInputElement;
    await screen.findByTestId("extensions-configuration-input-acme/a:name");
    fireEvent.change(input(), { target: { value: "ours" } });
    flush();
    screen.getByTestId("extensions-configuration-save").click();
    flush();
    await waitFor(() => expect(updateExtensionConfiguration).toHaveBeenCalledTimes(1));

    // Another window writes on top of our save before its answer arrives here.
    remote = "theirs";
    setCatalogRevision("C");
    flush();
    await waitFor(() => expect(getContributions).toHaveBeenCalledTimes(2));
    getContributions.mockRejectedValueOnce(new Error("reload failed"));
    answerSave({ view: { revision: "B" } });

    await waitFor(() => expect(getContributions).toHaveBeenCalledTimes(3));
    await waitFor(() => expect(input().value).toBe("theirs"));
  });
});
