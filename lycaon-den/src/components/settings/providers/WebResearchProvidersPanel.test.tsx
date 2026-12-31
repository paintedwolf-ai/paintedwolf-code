import { describe, expect, it, vi } from "vitest";
import { createSignal, flush } from "solid-js";
import { fireEvent, render, waitFor } from "@solidjs/testing-library";
import type {
  WebResearchProviderMeta,
  WebResearchProvidersResponse,
} from "../../../api/types.ts";
import { WebResearchProvidersPanel } from "./WebResearchProvidersPanel.tsx";

function braveMeta(
  overrides: Partial<WebResearchProviderMeta> = {},
): WebResearchProviderMeta {
  return {
    id: "brave",
    kind: "keyed",
    label: "Brave Search",
    roles: ["results"],
    default_enabled: true,
    configured: false,
    credential_present: false,
    credential_source: "none",
    credential_slot: "brave-search",
    ...overrides,
  };
}

function statusWith(
  meta: WebResearchProviderMeta,
): WebResearchProvidersResponse {
  return {
    direct: {
      configured: true,
      card: { provider_id: "direct", kind: "direct", label: "Direct search" },
    },
    providers: [meta],
  };
}

describe("WebResearchProvidersPanel identity-replace remount", () => {
  it("keeps the open card mounted across a credential-save status replace", async () => {
    // Each save returns a new status object with the same provider id; the open card
    // stays keyed on the id and keeps its in-progress state.
    const updatedMeta = braveMeta({ credential_present: true, credential_source: "stored" });
    const replaceWebResearchCredential = vi.fn().mockResolvedValue(updatedMeta);
    const getWebResearchProviders = vi.fn().mockResolvedValue(statusWith(updatedMeta));

    function Harness() {
      const [status, setStatus] = createSignal(statusWith(braveMeta()));
      return (
        <WebResearchProvidersPanel
          client={{ replaceWebResearchCredential, getWebResearchProviders } as never}
          status={status()}
          enabledIds={new Set(["brave"])}
          domainGuess={false}
          onDomainGuessChange={() => undefined}
          onStatus={setStatus}
          onAddProvider={() => undefined}
          onRemoveProvider={() => undefined}
        />
      );
    }

    const { getByTestId } = render(() => <Harness />);

    await waitFor(() => {
      expect(getByTestId("web-research-row-brave")).toBeTruthy();
    });
    fireEvent.click(getByTestId("web-research-row-brave"));
    await waitFor(() => {
      expect(getByTestId("web-research-card-brave")).toBeTruthy();
    });
    const cardBefore = getByTestId("web-research-card-brave");
    const keyInput = getByTestId("web-research-key-brave") as HTMLInputElement;
    fireEvent.input(keyInput, { target: { value: "brave-key-123" } });
    flush();

    fireEvent.click(getByTestId("web-research-save-key-brave"));
    await waitFor(() => {
      expect(replaceWebResearchCredential).toHaveBeenCalledWith(
        "brave",
        "brave-key-123",
      );
    });
    await waitFor(() => {
      expect(getByTestId("web-research-key-status-brave").textContent).toBe(
        "Key saved",
      );
    });

    expect(getByTestId("web-research-card-brave")).toBe(cardBefore);
  });

  it("remounts the detail when navigating back and selecting the direct card", async () => {
    function Harness() {
      const [status, setStatus] = createSignal(statusWith(braveMeta()));
      return (
        <WebResearchProvidersPanel
          client={{} as never}
          status={status()}
          enabledIds={new Set(["brave", "direct"])}
          domainGuess={false}
          onDomainGuessChange={() => undefined}
          onStatus={setStatus}
          onAddProvider={() => undefined}
          onRemoveProvider={() => undefined}
        />
      );
    }

    const { getByTestId } = render(() => <Harness />);

    await waitFor(() => getByTestId("web-research-row-brave"));
    fireEvent.click(getByTestId("web-research-row-brave"));
    await waitFor(() => getByTestId("web-research-card-brave"));

    fireEvent.click(getByTestId("web-research-back"));
    await waitFor(() => getByTestId("web-research-row-direct"));
    fireEvent.click(getByTestId("web-research-row-direct"));
    await waitFor(() => {
      expect(getByTestId("web-research-direct-card")).toBeTruthy();
    });
  });
});

const REJECTION = {
  code: "SUBSCRIPTION_TOKEN_INVALID",
  observed_at: "2026-11-23T00:00:00Z",
};

function stackexchangeMeta(
  overrides: Partial<WebResearchProviderMeta> = {},
): WebResearchProviderMeta {
  return {
    id: "stackexchange",
    kind: "keyless",
    label: "Stack Overflow",
    roles: ["results"],
    default_enabled: true,
    configured: true,
    credential_present: true,
    credential_source: "stored",
    credential_slot: "stackexchange",
    ...overrides,
  };
}

function renderPanel(
  initial: WebResearchProvidersResponse,
  client: Record<string, unknown>,
  enabled: string[],
) {
  function Harness() {
    const [status, setStatus] = createSignal(initial);
    return (
      <WebResearchProvidersPanel
        client={client as never}
        status={status()}
        enabledIds={new Set(enabled)}
        domainGuess={false}
        onDomainGuessChange={() => undefined}
        onStatus={setStatus}
        onAddProvider={() => undefined}
        onRemoveProvider={() => undefined}
      />
    );
  }
  return render(() => <Harness />);
}

describe("WebResearchProvidersPanel rejected credentials", () => {
  it("marks a standalone provider row, card and key field as rejected", async () => {
    const meta = braveMeta({
      configured: true,
      credential_present: true,
      credential_source: "stored",
      credential_rejected: REJECTION,
    });
    const { getByTestId } = renderPanel(statusWith(meta), {}, ["brave"]);

    const row = await waitFor(() => getByTestId("web-research-row-brave"));
    const rowStatus = row.querySelector(".den-settings-provider-status");
    expect(rowStatus?.getAttribute("data-configured")).toBe("false");
    expect(rowStatus?.textContent).toBe("Key rejected");

    fireEvent.click(row);
    const card = await waitFor(() => getByTestId("web-research-card-brave"));
    const cardStatus = card.querySelector("header .den-settings-provider-status")
      ?? card.querySelector(".den-settings-provider-status");
    expect(cardStatus?.getAttribute("data-configured")).toBe("false");

    const keyStatus = getByTestId("web-research-key-status-brave");
    expect(keyStatus.textContent).toBe("Key rejected");
    expect(keyStatus.getAttribute("data-configured")).toBe("false");
    expect(keyStatus.classList.contains("den-settings-warn")).toBe(true);
    expect(getByTestId("web-research-clear-key-brave")).toBeTruthy();
  });

  it("marks a Direct optional key as rejected", async () => {
    const status: WebResearchProvidersResponse = {
      direct: {
        configured: true,
        card: { provider_id: "direct", kind: "direct", label: "Direct search" },
      },
      providers: [stackexchangeMeta({ credential_rejected: REJECTION })],
    };
    const { getByTestId } = renderPanel(status, {}, ["direct"]);

    fireEvent.click(await waitFor(() => getByTestId("web-research-row-direct")));
    await waitFor(() => getByTestId("web-research-direct-credential-stackexchange"));
    const keyStatus = getByTestId("web-research-key-status-stackexchange");
    expect(keyStatus.textContent).toBe("Key rejected");
    expect(keyStatus.getAttribute("data-configured")).toBe("false");
    expect(keyStatus.classList.contains("den-settings-warn")).toBe(true);
  });

  it("reloads provider state after a provider test", async () => {
    const rejected = braveMeta({
      configured: true,
      credential_present: true,
      credential_source: "stored",
      credential_rejected: REJECTION,
    });
    const accepted = braveMeta({
      configured: true,
      credential_present: true,
      credential_source: "stored",
    });
    const testWebResearchProvider = vi.fn().mockResolvedValue({ ok: true, latency_ms: 12 });
    const getWebResearchProviders = vi.fn().mockResolvedValue(statusWith(accepted));
    const { getByTestId } = renderPanel(
      statusWith(rejected),
      { testWebResearchProvider, getWebResearchProviders },
      ["brave"],
    );

    fireEvent.click(await waitFor(() => getByTestId("web-research-row-brave")));
    await waitFor(() => getByTestId("web-research-card-brave"));
    expect(getByTestId("web-research-key-status-brave").textContent).toBe("Key rejected");

    fireEvent.click(getByTestId("web-research-test-brave"));
    await waitFor(() => {
      expect(getByTestId("web-research-key-status-brave").textContent).toBe("Key saved");
    });
    expect(testWebResearchProvider).toHaveBeenCalledWith("brave");
    expect(getWebResearchProviders).toHaveBeenCalledTimes(1);
    expect(getByTestId("web-research-key-status-brave").getAttribute("data-configured")).toBe("true");
  });

  it("reloads provider state after a Direct test", async () => {
    const withRejection: WebResearchProvidersResponse = {
      direct: {
        configured: true,
        card: { provider_id: "direct", kind: "direct", label: "Direct search" },
      },
      providers: [stackexchangeMeta({ credential_rejected: REJECTION })],
    };
    const cleared = { ...withRejection, providers: [stackexchangeMeta()] };
    const testWebResearchProvider = vi.fn().mockResolvedValue({ ok: false, message: "no results" });
    const getWebResearchProviders = vi.fn().mockResolvedValue(cleared);
    const { getByTestId } = renderPanel(
      withRejection,
      { testWebResearchProvider, getWebResearchProviders },
      ["direct"],
    );

    fireEvent.click(await waitFor(() => getByTestId("web-research-row-direct")));
    await waitFor(() => getByTestId("web-research-direct-credential-stackexchange"));
    fireEvent.click(getByTestId("web-research-direct-test"));
    await waitFor(() => {
      expect(getByTestId("web-research-key-status-stackexchange").textContent).toBe("Key saved");
    });
    expect(testWebResearchProvider).toHaveBeenCalledWith("direct");
    expect(getByTestId("web-research-direct-test-result").textContent).toContain("no results");
  });

  it("clears settled and drops late endpoint test results when config changes, and preserves test outcome on reload failure", async () => {
    const initial: WebResearchProviderMeta = {
      id: "searxng",
      kind: "keyless_endpoint",
      label: "SearXNG",
      roles: ["results"],
      configured: true,
      credential_present: false,
      config: { endpoint: "http://127.0.0.1:8888" },
    };
    const updated: WebResearchProviderMeta = {
      ...initial,
      config: { endpoint: "http://127.0.0.1:9999" },
    };
    let resolveLateTest!: (res: { ok: boolean; latency_ms?: number; message?: string }) => void;
    const lateTest = new Promise<{ ok: boolean; latency_ms?: number; message?: string }>((resolve) => {
      resolveLateTest = resolve;
    });
    const testWebResearchProvider = vi.fn()
      .mockResolvedValueOnce({ ok: true, latency_ms: 12 })
      .mockReturnValueOnce(lateTest);
    const updateWebResearchProvider = vi.fn().mockResolvedValue(updated);
    const getWebResearchProviders = vi.fn()
      .mockRejectedValueOnce(new Error("reload failed after test"))
      .mockResolvedValue({
        direct: { configured: false, card: { provider_id: "direct", kind: "direct", label: "Direct" } },
        providers: [updated],
      });

    const { getByTestId, queryByTestId } = renderPanel(
      statusWith(initial),
      { testWebResearchProvider, updateWebResearchProvider, getWebResearchProviders },
      ["searxng"],
    );

    fireEvent.click(await waitFor(() => getByTestId("web-research-row-searxng")));
    await waitFor(() => getByTestId("web-research-card-searxng"));

    // 1. Primary test outcome survives secondary reload failure.
    fireEvent.click(getByTestId("web-research-test-searxng"));
    await waitFor(() => {
      expect(getByTestId("web-research-test-result-searxng").textContent).toContain("12 ms");
    });

    // 2. Start a second test, then save a new endpoint before it settles.
    fireEvent.click(getByTestId("web-research-test-searxng"));
    const endpointInput = getByTestId("web-research-endpoint-searxng") as HTMLInputElement;
    endpointInput.value = "http://127.0.0.1:9999";
    fireEvent.input(endpointInput);
    fireEvent.click(getByTestId("web-research-save-config-searxng"));
    await waitFor(() => expect(updateWebResearchProvider).toHaveBeenCalledOnce());

    // Settled result was cleared on save.
    expect(queryByTestId("web-research-test-result-searxng")).toBeNull();

    // The answer for the old endpoint reaches the panel and is ignored.
    resolveLateTest({ ok: true, latency_ms: 99 });
    await new Promise((resolve) => setTimeout(resolve, 0));
    flush();
    expect(queryByTestId("web-research-test-result-searxng")).toBeNull();

    // A settled result belongs to the endpoint it tested, so the next save clears it.
    testWebResearchProvider.mockResolvedValueOnce({ ok: true, latency_ms: 7 });
    fireEvent.click(getByTestId("web-research-test-searxng"));
    await waitFor(() =>
      expect(getByTestId("web-research-test-result-searxng").textContent).toContain("7 ms"));
    fireEvent.input(endpointInput, { target: { value: "http://127.0.0.1:7777" } });
    flush();
    fireEvent.click(getByTestId("web-research-save-config-searxng"));
    await waitFor(() => expect(updateWebResearchProvider).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(queryByTestId("web-research-test-result-searxng")).toBeNull());
  });

  it.each([
    { mutation: "save", order: "newer-first" },
    { mutation: "save", order: "older-first" },
    { mutation: "clear", order: "newer-first" },
    { mutation: "clear", order: "older-first" },
  ] as const)(
    "orders status publications across earlier read and newer $mutation ($order)",
    async ({ mutation, order }) => {
      const initial = mutation === "save"
        ? braveMeta({ configured: false, credential_present: false, credential_source: "none" })
        : braveMeta({ configured: true, credential_present: true, credential_source: "stored" });
      const staleSnapshot = statusWith(
        mutation === "save"
          ? braveMeta({ configured: false, credential_present: false, credential_source: "none", credential_rejected: REJECTION })
          : braveMeta({ configured: true, credential_present: true, credential_source: "stored" }),
      );
      const freshSnapshot = statusWith(
        mutation === "save"
          ? braveMeta({ configured: true, credential_present: true, credential_source: "stored" })
          : braveMeta({ configured: false, credential_present: false, credential_source: "none" }),
      );

      let resolveEarlierRead!: (res: WebResearchProvidersResponse) => void;
      const earlierRead = new Promise<WebResearchProvidersResponse>((resolve) => {
        resolveEarlierRead = resolve;
      });
      let resolveNewerRead!: (res: WebResearchProvidersResponse) => void;
      const newerRead = new Promise<WebResearchProvidersResponse>((resolve) => {
        resolveNewerRead = resolve;
      });

      const getWebResearchProviders = vi.fn()
        .mockReturnValueOnce(earlierRead)
        .mockReturnValueOnce(newerRead);
      const testWebResearchProvider = vi.fn().mockResolvedValue({ ok: true, latency_ms: 8 });
      const replaceWebResearchCredential = vi.fn().mockResolvedValue(freshSnapshot.providers[0]);
      const deleteWebResearchCredential = vi.fn().mockResolvedValue(freshSnapshot.providers[0]);

      const { getByTestId, unmount } = renderPanel(
        statusWith(initial),
        {
          getWebResearchProviders,
          testWebResearchProvider,
          replaceWebResearchCredential,
          deleteWebResearchCredential,
        },
        ["brave"],
      );

      try {
        fireEvent.click(await waitFor(() => getByTestId("web-research-row-brave")));
        await waitFor(() => getByTestId("web-research-card-brave"));

        // Start an earlier status read via testProvider's post-test reload.
        fireEvent.click(getByTestId("web-research-test-brave"));
        await waitFor(() => expect(getWebResearchProviders).toHaveBeenCalledTimes(1));

        // Perform a newer credential save or clear while the earlier read is still pending.
        if (mutation === "save") {
          fireEvent.input(getByTestId("web-research-key-brave"), {
            target: { value: "fresh-brave-key" },
          });
          flush();
          fireEvent.click(getByTestId("web-research-save-key-brave"));
        } else {
          fireEvent.click(getByTestId("web-research-clear-key-brave"));
        }
        await waitFor(() => expect(getWebResearchProviders).toHaveBeenCalledTimes(2));

        if (order === "newer-first") {
          resolveNewerRead(freshSnapshot);
          await waitFor(() => {
            expect(getByTestId("web-research-key-status-brave").textContent).toBe(
              mutation === "save" ? "Key saved" : "No key saved",
            );
          });
          resolveEarlierRead(staleSnapshot);
          await Promise.resolve();
          await Promise.resolve();
        } else {
          resolveEarlierRead(staleSnapshot);
          await Promise.resolve();
          await Promise.resolve();
          resolveNewerRead(freshSnapshot);
          await waitFor(() => {
            expect(getByTestId("web-research-key-status-brave").textContent).toBe(
              mutation === "save" ? "Key saved" : "No key saved",
            );
          });
        }

        expect(getByTestId("web-research-key-status-brave").textContent).toBe(
          mutation === "save" ? "Key saved" : "No key saved",
        );
      } finally {
        unmount();
      }
    },
  );

  it.each([
    { removal: "succeeds", status: "Key rejected" },
    { removal: "fails", status: "Key saved" },
  ])("treats a status read from before a key removal that $removal", async ({ removal, status }) => {
    const stored = { configured: true, credential_present: true, credential_source: "stored" as const };
    let answerEarlierRead!: (res: WebResearchProvidersResponse) => void;
    const getWebResearchProviders = vi.fn()
      .mockReturnValueOnce(new Promise((resolve) => { answerEarlierRead = resolve; }))
      .mockRejectedValue(new Error("reload failed"));
    const deleteWebResearchCredential = removal === "succeeds"
      ? vi.fn().mockResolvedValue(undefined)
      : vi.fn().mockRejectedValue(new Error("removal refused"));
    const { getByTestId, unmount } = renderPanel(
      statusWith(braveMeta({ ...stored, credential_rejected: REJECTION })),
      {
        getWebResearchProviders,
        deleteWebResearchCredential,
        testWebResearchProvider: vi.fn().mockResolvedValue({ ok: true, latency_ms: 9 }),
      },
      ["brave"],
    );
    try {
      fireEvent.click(await waitFor(() => getByTestId("web-research-row-brave")));
      fireEvent.click(await waitFor(() => getByTestId("web-research-test-brave")));
      await waitFor(() => expect(getWebResearchProviders).toHaveBeenCalledTimes(1));
      fireEvent.click(getByTestId("web-research-clear-key-brave"));
      await waitFor(() => expect(deleteWebResearchCredential).toHaveBeenCalledTimes(1));
      await new Promise((resolve) => setTimeout(resolve, 0));

      // The earlier read saw the key; it counts only while the key is still there.
      answerEarlierRead(statusWith(braveMeta(stored)));
      await new Promise((resolve) => setTimeout(resolve, 0));
      flush();
      expect(getByTestId("web-research-key-status-brave").textContent).toBe(status);
    } finally {
      unmount();
    }
  });

  it("still publishes an earlier status read when a newer read fails", async () => {
    const initial = braveMeta({
      configured: true,
      credential_present: true,
      credential_source: "stored",
      credential_rejected: REJECTION,
    });
    const recovered = statusWith(
      braveMeta({
        configured: true,
        credential_present: true,
        credential_source: "stored",
      }),
    );

    let resolveEarlierRead!: (res: WebResearchProvidersResponse) => void;
    const earlierRead = new Promise<WebResearchProvidersResponse>((resolve) => {
      resolveEarlierRead = resolve;
    });
    let rejectNewerRead!: (err: Error) => void;
    const newerRead = new Promise<WebResearchProvidersResponse>((_resolve, reject) => {
      rejectNewerRead = reject;
    });

    const getWebResearchProviders = vi.fn()
      .mockReturnValueOnce(earlierRead)
      .mockReturnValueOnce(newerRead);
    const testWebResearchProvider = vi.fn().mockResolvedValue({ ok: true, latency_ms: 9 });
    const replaceWebResearchCredential = vi.fn().mockResolvedValue(recovered.providers[0]);

    const { getByTestId, unmount } = renderPanel(
      statusWith(initial),
      { getWebResearchProviders, testWebResearchProvider, replaceWebResearchCredential },
      ["brave"],
    );

    try {
      fireEvent.click(await waitFor(() => getByTestId("web-research-row-brave")));
      await waitFor(() => getByTestId("web-research-card-brave"));
      expect(getByTestId("web-research-key-status-brave").textContent).toBe("Key rejected");

      // Start an earlier read (via testProvider reload).
      fireEvent.click(getByTestId("web-research-test-brave"));
      await waitFor(() => expect(getWebResearchProviders).toHaveBeenCalledTimes(1));

      // Start a newer read (via saveCredential) and make it fail.
      fireEvent.input(getByTestId("web-research-key-brave"), {
        target: { value: "retry-key" },
      });
      flush();
      fireEvent.click(getByTestId("web-research-save-key-brave"));
      await waitFor(() => expect(getWebResearchProviders).toHaveBeenCalledTimes(2));

      rejectNewerRead(new Error("transient reload failure"));
      await Promise.resolve();
      await Promise.resolve();

      // The earlier read resolves and must still publish since no newer read succeeded.
      resolveEarlierRead(recovered);
      await waitFor(() => {
        expect(getByTestId("web-research-key-status-brave").textContent).toBe("Key saved");
      });
    } finally {
      unmount();
    }
  });

  it("invalidates Direct test results when a bundled key is saved or cleared, but not for an unrelated key", async () => {
    const seEmpty = stackexchangeMeta({
      credential_present: false,
      credential_source: "none",
    });
    const seSaved = stackexchangeMeta({
      credential_present: true,
      credential_source: "stored",
    });
    const braveEmpty = braveMeta({
      configured: false,
      credential_present: false,
      credential_source: "none",
    });
    const braveSaved = braveMeta({
      configured: true,
      credential_present: true,
      credential_source: "stored",
    });

    const initial: WebResearchProvidersResponse = {
      direct: {
        configured: true,
        card: { provider_id: "direct", kind: "direct", label: "Direct search" },
      },
      providers: [seEmpty, braveEmpty],
    };
    let currentProviders = [seEmpty, braveEmpty];
    const currentStatus = (): WebResearchProvidersResponse => ({
      direct: initial.direct,
      providers: currentProviders,
    });

    let resolveInFlightDirectTest!: (res: { ok: boolean; latency_ms?: number }) => void;
    const inFlightDirectTest = new Promise<{ ok: boolean; latency_ms?: number }>((resolve) => {
      resolveInFlightDirectTest = resolve;
    });
    const testWebResearchProvider = vi.fn()
      .mockResolvedValueOnce({ ok: true, latency_ms: 15 })
      .mockResolvedValueOnce({ ok: true, latency_ms: 16 })
      .mockReturnValueOnce(inFlightDirectTest)
      .mockResolvedValueOnce({ ok: true, latency_ms: 17 });
    const replaceWebResearchCredential = vi.fn(async (id: string) => {
      currentProviders = currentProviders.map((p) =>
        p.id === id ? (id === "stackexchange" ? seSaved : braveSaved) : p,
      );
      return currentProviders.find((p) => p.id === id);
    });
    const deleteWebResearchCredential = vi.fn(async (id: string) => {
      currentProviders = currentProviders.map((p) =>
        p.id === id ? (id === "stackexchange" ? seEmpty : braveEmpty) : p,
      );
      return currentProviders.find((p) => p.id === id);
    });
    const getWebResearchProviders = vi.fn(async () => currentStatus());

    const { getByTestId, queryByTestId, unmount } = renderPanel(
      initial,
      {
        testWebResearchProvider,
        replaceWebResearchCredential,
        deleteWebResearchCredential,
        getWebResearchProviders,
      },
      ["direct", "brave"],
    );

    try {
      // 1. Run Direct test, then save bundled key (stackexchange) -> Direct result is invalidated.
      fireEvent.click(await waitFor(() => getByTestId("web-research-row-direct")));
      await waitFor(() => getByTestId("web-research-direct-test"));
      fireEvent.click(getByTestId("web-research-direct-test"));
      await waitFor(() => {
        expect(getByTestId("web-research-direct-test-result").textContent).toContain("15 ms");
      });

      fireEvent.input(getByTestId("web-research-key-stackexchange"), {
        target: { value: "se-key-1" },
      });
      flush();
      fireEvent.click(getByTestId("web-research-save-key-stackexchange"));
      await waitFor(() => expect(replaceWebResearchCredential).toHaveBeenCalledWith("stackexchange", "se-key-1"));
      await waitFor(() => {
        expect(queryByTestId("web-research-direct-test-result")).toBeNull();
      });

      // 2. Run Direct test again, then clear bundled key -> Direct result is invalidated.
      fireEvent.click(getByTestId("web-research-direct-test"));
      await waitFor(() => {
        expect(getByTestId("web-research-direct-test-result").textContent).toContain("16 ms");
      });
      fireEvent.click(getByTestId("web-research-clear-key-stackexchange"));
      await waitFor(() => expect(deleteWebResearchCredential).toHaveBeenCalledWith("stackexchange"));
      await waitFor(() => {
        expect(queryByTestId("web-research-direct-test-result")).toBeNull();
      });

      // 3. Start an in-flight Direct test, save bundled key, then let the old test finish -> ignored.
      fireEvent.click(getByTestId("web-research-direct-test"));
      fireEvent.input(getByTestId("web-research-key-stackexchange"), {
        target: { value: "se-key-2" },
      });
      flush();
      fireEvent.click(getByTestId("web-research-save-key-stackexchange"));
      await waitFor(() => {
        expect(replaceWebResearchCredential).toHaveBeenCalledWith("stackexchange", "se-key-2");
        expect(getByTestId("web-research-key-status-stackexchange").textContent).toBe("Key saved");
      });
      resolveInFlightDirectTest({ ok: true, latency_ms: 99 });
      await Promise.resolve();
      await Promise.resolve();
      expect(queryByTestId("web-research-direct-test-result")).toBeNull();

      // 4. Run Direct test, then save & clear an unrelated key (brave) -> Direct result stays intact.
      flush();
      fireEvent.click(getByTestId("web-research-direct-test"));
      await waitFor(() => {
        expect(getByTestId("web-research-direct-test-result").textContent).toContain("17 ms");
      });
      fireEvent.click(getByTestId("web-research-back"));
      fireEvent.click(await waitFor(() => getByTestId("web-research-row-brave")));
      await waitFor(() => getByTestId("web-research-card-brave"));

      fireEvent.input(getByTestId("web-research-key-brave"), {
        target: { value: "brave-unrelated-key" },
      });
      flush();
      fireEvent.click(getByTestId("web-research-save-key-brave"));
      await waitFor(() => {
        expect(replaceWebResearchCredential).toHaveBeenCalledWith("brave", "brave-unrelated-key");
        expect(getByTestId("web-research-key-status-brave").textContent).toBe("Key saved");
      });
      fireEvent.click(await waitFor(() => getByTestId("web-research-clear-key-brave")));
      await waitFor(() => {
        expect(deleteWebResearchCredential).toHaveBeenCalledWith("brave");
        expect(getByTestId("web-research-key-status-brave").textContent).toBe("No key saved");
      });

      fireEvent.click(getByTestId("web-research-back"));
      fireEvent.click(await waitFor(() => getByTestId("web-research-row-direct")));
      await waitFor(() => {
        expect(getByTestId("web-research-direct-test-result").textContent).toContain("17 ms");
      });
    } finally {
      unmount();
    }
  });
});
