import { render, screen, waitFor } from "@solidjs/testing-library";
import { createMemo, createSignal, flush, For } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { createPreparation, PRESENTATION_LOADING_GRACE_MS } from "./presentation.ts";
import { PresentationProvider } from "./presentation-context.tsx";
import { ResidentPresenceProvider } from "./resident-presence-context.tsx";
import { createSurfaceQuery } from "./surface-query.ts";

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (error: Error) => void;
  const promise = new Promise<T>((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
}

describe("surface queries", () => {
  it("publishes a command reply to the identity captured before navigation", async () => {
    const client = {};
    const [key, setKey] = createSignal("a");
    let query!: ReturnType<typeof createSurfaceQuery<{ client: object; key: string }, string>>;
    render(() => {
      query = createSurfaceQuery({ name: "rows", source: () => ({ client, key: key() }), load: async ({ key }) => key });
      return null;
    });
    await waitFor(() => expect(query.value()).toBe("a"));
    const command = query.capture();
    setKey("b");
    await waitFor(() => expect(query.value()).toBe("b"));
    command.publish("updated a");
    expect(query.value()).toBe("b");
    expect(command.current()).toBe(false);
  });
  it("shares acquisition and prepares only after the complete projection settles", async () => {
    const client = {};
    const pending = deferred<string[]>();
    const load = vi.fn(() => pending.promise);
    const preparation = createPreparation();
    const Consumer = () => {
      const query = createSurfaceQuery({ name: "rows", source: () => ({ client, key: "a" }), load });
      return <span>{query.value()?.join(",")}</span>;
    };
    const view = render(() => <PresentationProvider preparation={preparation}><Consumer /><Consumer /></PresentationProvider>);
    expect(preparation.ready()).toBe(false);
    await waitFor(() => expect(load).toHaveBeenCalledTimes(1));
    pending.resolve(["ready"]);
    await waitFor(() => expect(preparation.ready()).toBe(true));
    expect(view.container.textContent).toBe("readyready");
  });

  it("keeps a shared request alive through equal-key rebuilds and aborts it after the last consumer leaves", async () => {
    const client = {};
    const [address, setAddress] = createSignal({ client, key: "a", label: "First" });
    const pending = deferred<string>();
    const load = vi.fn((_source: ReturnType<typeof address>, _signal: AbortSignal) => pending.promise);
    const Consumer = () => {
      createSurfaceQuery({ name: "rows", source: address, load });
      return null;
    };
    const first = render(Consumer);
    const second = render(Consumer);
    await waitFor(() => expect(load).toHaveBeenCalledOnce());
    const signal = load.mock.calls[0]![1];

    setAddress({ client, key: "a", label: "Renamed" });
    flush();
    expect(load).toHaveBeenCalledOnce();
    expect(signal.aborted).toBe(false);
    first.unmount();
    expect(signal.aborted).toBe(false);
    second.unmount();
    expect(signal.aborted).toBe(true);
  });

  it("delays cold loading feedback and clears it as soon as the read settles", async () => {
    vi.useFakeTimers();
    try {
      const client = {};
      const pending = deferred<string>();
      const view = render(() => {
        const query = createSurfaceQuery({ name: "rows", source: () => ({ client, key: "a" }), load: () => pending.promise });
        return <output>{query.showLoading() ? "Loading" : query.value() ?? ""}</output>;
      });
      await vi.advanceTimersByTimeAsync(PRESENTATION_LOADING_GRACE_MS - 1);
      expect(view.container.textContent).toBe("");
      await vi.advanceTimersByTimeAsync(1);
      expect(view.container.textContent).toBe("Loading");
      pending.resolve("Ready");
      await vi.advanceTimersByTimeAsync(0);
      expect(view.container.textContent).toBe("Ready");
    } finally {
      vi.useRealTimers();
    }
  });

  it("retains same-scope results but never displays another project's late response", async () => {
    const client = {};
    const [address, setAddress] = createSignal({ key: "a:1", project: "a" });
    const second = deferred<string>();
    const third = deferred<string>();
    const load = vi.fn(({ key }: { key: string }) => key === "a:1" ? Promise.resolve("first") : key === "a:2" ? second.promise : third.promise);
    let query!: ReturnType<typeof createSurfaceQuery<{ client: object; key: string; project: string }, string>>;
    render(() => {
      query = createSurfaceQuery({ name: "rows", source: () => ({ client, ...address() }), scope: (source) => source.project, load });
      const rows = createMemo(() => query.value() ? [{ label: query.value()! }] : []);
      return <For each={rows()}>{(row) => <input aria-label={row.label} />}</For>;
    });
    const field = await screen.findByRole("textbox", { name: "first" }) as HTMLInputElement;
    field.value = "unfinished edit";
    setAddress({ key: "a:2", project: "a" });
    expect(query.value()).toBe("first");
    expect(screen.getByRole("textbox", { name: "first" })).toBe(field);
    expect(field.value).toBe("unfinished edit");
    expect(query.displayed()?.source.key).toBe("a:1");
    setAddress({ key: "b:1", project: "b" });
    flush();
    expect(query.value()).toBeUndefined();
    second.resolve("late a");
    third.resolve("new b");
    await waitFor(() => expect(query.value()).toBe("new b"));
    expect(query.displayed()?.source.project).toBe("b");
  });

  it("keeps a displayed result through refresh failure and distinguishes cold failure from empty", async () => {
    const client = {};
    const load = vi.fn<() => Promise<string[]>>().mockResolvedValueOnce(["first"]).mockRejectedValueOnce(new Error("Unavailable"));
    let query!: ReturnType<typeof createSurfaceQuery<{ client: object; key: string }, string[]>>;
    render(() => {
      query = createSurfaceQuery({ name: "rows", source: () => ({ client, key: "a" }), load });
      return null;
    });
    await waitFor(() => expect(query.value()).toEqual(["first"]));
    await query.refresh();
    expect(query.value()).toEqual(["first"]);
    expect(query.error()).toBe("Unavailable");
    expect(query.ready()).toBe(true);

    // Cold failure leaves value undefined and ready true so the surface can show the error.
    const coldLoad = vi.fn<() => Promise<string[]>>()
      .mockRejectedValueOnce(new Error("Cold offline"))
      .mockResolvedValueOnce(["recovered"]);
    let coldQuery!: ReturnType<typeof createSurfaceQuery<{ client: object; key: string }, string[]>>;
    render(() => {
      coldQuery = createSurfaceQuery({ name: "cold-rows", source: () => ({ client, key: "b" }), load: coldLoad });
      return null;
    });
    await waitFor(() => expect(coldQuery.error()).toBe("Cold offline"));
    expect(coldQuery.value()).toBeUndefined();
    expect(coldQuery.ready()).toBe(true);
    await coldQuery.refresh();
    expect(coldQuery.value()).toEqual(["recovered"]);
    expect(coldQuery.error()).toBeUndefined();
    expect(coldQuery.ready()).toBe(true);
  });

  it("stops idle acquisition and revalidates a retained view once on activation", async () => {
    const client = {};
    const [presence, setPresence] = createSignal<"active" | "idle">("idle");
    const load = vi.fn<() => Promise<string>>().mockResolvedValue("ready");
    const Consumer = () => {
      const query = createSurfaceQuery({ name: "rows", source: () => ({ client, key: "a" }), load });
      return <span>{query.value()}</span>;
    };
    render(() => <ResidentPresenceProvider presence={presence()}><Consumer /></ResidentPresenceProvider>);
    expect(load).not.toHaveBeenCalled();
    setPresence("active");
    await waitFor(() => expect(load).toHaveBeenCalledTimes(1));
    setPresence("idle");
    flush();
    setPresence("active");
    await waitFor(() => expect(load).toHaveBeenCalledTimes(2));
  });

  it("keeps immutable data and pagination when a tab reactivates", async () => {
    const client = {};
    const [presence, setPresence] = createSignal<"active" | "idle">("active");
    const load = vi.fn<() => Promise<string[]>>().mockResolvedValue(["first"]);
    let query!: ReturnType<typeof createSurfaceQuery<{ client: object; key: string }, string[]>>;
    const Consumer = () => {
      query = createSurfaceQuery({ name: "immutable", source: () => ({ client, key: "a" }), load, revalidateOnActivation: false });
      return <span>{query.value()?.join(",")}</span>;
    };
    render(() => <ResidentPresenceProvider presence={presence()}><Consumer /></ResidentPresenceProvider>);
    await waitFor(() => expect(query.value()).toEqual(["first"]));
    query.publish(["first", "second"]);
    setPresence("idle");
    flush();
    setPresence("active");
    await Promise.resolve();
    expect(query.value()).toEqual(["first", "second"]);
    expect(load).toHaveBeenCalledOnce();
    await query.refresh();
    expect(load).toHaveBeenCalledTimes(2);
  });

  it("revalidates cached data when a consumer is remounted", async () => {
    const client = {};
    const load = vi.fn<() => Promise<string>>().mockResolvedValueOnce("first").mockResolvedValueOnce("second");
    const Consumer = () => {
      const query = createSurfaceQuery({ name: "rows", source: () => ({ client, key: "a" }), load });
      return <span>{query.value()}</span>;
    };
    const first = render(Consumer);
    await waitFor(() => expect(first.container.textContent).toBe("first"));
    first.unmount();
    const second = render(Consumer);
    expect(second.container.textContent).toBe("first");
    await waitFor(() => expect(second.container.textContent).toBe("second"));
    expect(load).toHaveBeenCalledTimes(2);
  });

  it("starts a fresh load when a surface remounts immediately after aborting an in-flight read", async () => {
    const client = {};
    const firstPending = deferred<string>();
    const secondPending = deferred<string>();
    const signals: AbortSignal[] = [];
    const load = vi.fn((_source: { client: object; key: string }, signal: AbortSignal) => {
      signals.push(signal);
      return signals.length === 1 ? firstPending.promise : secondPending.promise;
    });
    const Consumer = () => {
      const query = createSurfaceQuery({ name: "rows", source: () => ({ client, key: "a" }), load });
      return <span>{query.value() ?? ""}</span>;
    };

    const first = render(Consumer);
    await waitFor(() => expect(load).toHaveBeenCalledTimes(1));
    expect(signals[0]?.aborted).toBe(false);

    // Unmount aborts the in-flight read; remount immediately before the abandoned read settles.
    first.unmount();
    expect(signals[0]?.aborted).toBe(true);

    const second = render(Consumer);
    await waitFor(() => expect(load).toHaveBeenCalledTimes(2));
    expect(signals[1]?.aborted).toBe(false);

    secondPending.resolve("loaded-after-remount");
    await waitFor(() => expect(second.container.textContent).toBe("loaded-after-remount"));
    second.unmount();
  });

  it("restores retained data when remounting after a failed refresh", async () => {
    const client = {};
    const pending = deferred<string>();
    const load = vi.fn<() => Promise<string>>().mockResolvedValueOnce("first")
      .mockRejectedValueOnce(new Error("Unavailable")).mockReturnValueOnce(pending.promise);
    let query!: ReturnType<typeof createSurfaceQuery<{ client: object; key: string }, string>>;
    const Consumer = () => {
      query = createSurfaceQuery({ name: "rows", source: () => ({ client, key: "a" }), load });
      return <span>{query.value()}</span>;
    };
    const first = render(Consumer);
    await waitFor(() => expect(query.value()).toBe("first"));
    await query.refresh();
    expect(query.error()).toBe("Unavailable");
    first.unmount();
    const reopened = render(Consumer);
    expect(reopened.container.textContent).toBe("first");
    expect(query.coldPending()).toBe(false);
    pending.resolve("updated");
    await waitFor(() => expect(reopened.container.textContent).toBe("updated"));
  });

  it("publishes a prepared empty result without reading it again on reveal", async () => {
    const client = {};
    const [presence, setPresence] = createSignal<"active" | "pending">("pending");
    const load = vi.fn<() => Promise<string[]>>().mockResolvedValue([]);
    let query!: ReturnType<typeof createSurfaceQuery<{ client: object; key: string }, string[]>>;
    const Consumer = () => {
      query = createSurfaceQuery({ name: "rows", source: () => ({ client, key: "a" }), load });
      return null;
    };
    render(() => <ResidentPresenceProvider presence={presence()}><Consumer /></ResidentPresenceProvider>);
    await waitFor(() => expect(query.value()).toEqual([]));
    setPresence("active");
    expect(query.loading()).toBe(false);
    await Promise.resolve();
    expect(load).toHaveBeenCalledTimes(1);
  });

  it("retains the currently displayed record in cache while a replacement key loads", async () => {
    const client = {};
    const [key, setKey] = createSignal("page:0");
    const pendingReplacement = deferred<string>();
    let query!: ReturnType<typeof createSurfaceQuery<{ client: object; key: string }, string>>;
    render(() => {
      query = createSurfaceQuery({
        name: "paged-cache-retention",
        source: () => ({ client, key: key() }),
        scope: () => "shared",
        load: ({ key: k }) =>
          k === "page:replacement" ? pendingReplacement.promise : Promise.resolve(`loaded:${k}`),
      });
      return null;
    });

    await waitFor(() => expect(query.value()).toBe("loaded:page:0"));
    setKey("page:replacement");
    flush();
    expect(query.displayed()?.source.key).toBe("page:0");

    // Fill the same domain beyond default 64-entry cache capacity while page:0 is still displayed.
    const [fillerKey, setFillerKey] = createSignal("filler:0");
    const filler = render(() => {
      createSurfaceQuery({
        name: "paged-cache-retention",
        source: () => ({ client, key: fillerKey() }),
        load: ({ key: k }) => Promise.resolve(k),
      });
      return null;
    });
    for (let i = 1; i <= 70; i++) {
      setFillerKey(`filler:${i}`);
      flush();
    }
    filler.unmount();

    // If page:0 was evicted and disposed, captureDisplayed().publish is silently dropped.
    const displayed = query.captureDisplayed();
    expect(displayed.source?.key).toBe("page:0");
    displayed.publish("loaded:page:0+more");
    flush();
    expect(query.value()).toBe("loaded:page:0+more");
  });
});
