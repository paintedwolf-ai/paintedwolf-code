// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { byTestid, isVisible, resolve } from "./core.ts";
import { installLycaonDriver } from "./page-api.ts";

class FakeXMLHttpRequest extends EventTarget {
  static instances: FakeXMLHttpRequest[] = [];
  static throwOnNextSend: Error | null = null;
  readyState = 0;
  status = 0;
  method = "";
  url = "";
  sentBodies: unknown[] = [];
  inFlight = false;

  constructor() {
    super();
    FakeXMLHttpRequest.instances.push(this);
  }

  open(method: string, url: string | URL): void {
    this.method = String(method);
    this.url = String(url);
    this.inFlight = false;
    this.status = 0;
    this.readyState = 1;
    this.dispatchEvent(new Event("readystatechange"));
  }

  send(body?: unknown): void {
    if (this.readyState !== 1 || this.inFlight) {
      throw new DOMException("InvalidStateError", "InvalidStateError");
    }
    if (FakeXMLHttpRequest.throwOnNextSend) {
      const err = FakeXMLHttpRequest.throwOnNextSend;
      FakeXMLHttpRequest.throwOnNextSend = null;
      throw err;
    }
    this.sentBodies.push(body);
    this.inFlight = true;
  }

  abort(): void {
    if (!this.inFlight) return;
    this.inFlight = false;
    this.status = 0;
    this.readyState = 4;
    this.dispatchEvent(new Event("abort"));
    this.dispatchEvent(new Event("loadend"));
  }

  finish(status: number): void {
    this.inFlight = false;
    this.status = status;
    this.readyState = 4;
    this.dispatchEvent(new Event("load"));
    this.dispatchEvent(new Event("loadend"));
  }
}

describe("semantic driver XHR idle tracking", () => {
  const origXhr = window.XMLHttpRequest;
  const origFetch = window.fetch;
  let fetchResolvers: Array<(response: Response) => void> = [];

  beforeEach(() => {
    FakeXMLHttpRequest.instances = [];
    FakeXMLHttpRequest.throwOnNextSend = null;
    fetchResolvers = [];
    delete window.__lycaonPending;
    delete window.__lycaonMutations;
    delete window.__lycaonRequests;
    delete window.__lycaonDriver;
    // Fresh subclass per test so installIdleHooks wraps a clean prototype each run.
    class IsolatedFakeXHR extends FakeXMLHttpRequest {}
    window.XMLHttpRequest = IsolatedFakeXHR as unknown as typeof XMLHttpRequest;
    window.fetch = (() =>
      new Promise<Response>((resolve) => {
        fetchResolvers.push(resolve);
      })) as typeof fetch;
  });

  afterEach(() => {
    window.XMLHttpRequest = origXhr;
    window.fetch = origFetch;
    delete window.__lycaonPending;
    delete window.__lycaonMutations;
    delete window.__lycaonRequests;
    delete window.__lycaonDriver;
    document.body.replaceChildren();
  });

  it("does not hold idle when XHR.open is called without send", async () => {
    const driver = installLycaonDriver();
    const xhr = new XMLHttpRequest();
    xhr.open("GET", "/unsent");
    expect(window.__lycaonPending).toBe(0);
    const idle = await driver.waitIdle({ timeout_ms: 500, settle_ms: 20 });
    expect(idle.ok).toBe(true);
  });

  it("tracks reused XHR, duplicate/failed send, reopen in-flight, abort, and concurrent fetch without fabricating records", async () => {
    const driver = installLycaonDriver();
    const started = driver.beginEffect();

    // 1. Concurrent fetch keeps pending = 1 until it settles.
    const fetchPromise = window.fetch("/api/concurrent");
    expect(window.__lycaonPending).toBe(1);

    // 2. Unopened send throws InvalidStateError without fabricating a record or changing pending.
    const unopened = new XMLHttpRequest() as unknown as FakeXMLHttpRequest;
    expect(() => unopened.send()).toThrow("InvalidStateError");
    expect(window.__lycaonPending).toBe(1);

    // 3. Duplicate send during an active request throws InvalidStateError while
    // original stays pending and finishes with 200.
    const xhr = new XMLHttpRequest() as unknown as FakeXMLHttpRequest;
    xhr.open("GET", "/api/first");
    expect(window.__lycaonPending).toBe(1);
    xhr.send("body-1");
    expect(window.__lycaonPending).toBe(2);
    expect(() => xhr.send("dup-body")).toThrow("InvalidStateError");
    expect(window.__lycaonPending).toBe(2);
    xhr.finish(200);
    expect(window.__lycaonPending).toBe(1);

    // 4. XHR reuse: second request settles once without double-decrementing concurrent fetch.
    xhr.open("POST", "/api/second");
    xhr.send("body-2");
    expect(window.__lycaonPending).toBe(2);
    xhr.finish(201);
    expect(window.__lycaonPending).toBe(1);

    // 5. Reopen while in-flight settles the prior request once as failed and keeps the new open unsent.
    xhr.open("GET", "/api/in-flight");
    xhr.send();
    expect(window.__lycaonPending).toBe(2);
    xhr.open("GET", "/api/after-reopen");
    expect(window.__lycaonPending).toBe(1);

    // 6. Synchronous failed send (request never started) rolls back pending without fabricating a failed record.
    FakeXMLHttpRequest.throwOnNextSend = new Error("send failed");
    expect(() => xhr.send()).toThrow("send failed");
    expect(window.__lycaonPending).toBe(1);

    // 7. Aborted request settles once as failed.
    xhr.open("DELETE", "/api/aborted");
    xhr.send();
    expect(window.__lycaonPending).toBe(2);
    xhr.abort();
    expect(window.__lycaonPending).toBe(1);

    // 8. Concurrent fetch finishes -> pending returns to 0.
    fetchResolvers[0]!({ status: 204 } as Response);
    await fetchPromise;
    expect(window.__lycaonPending).toBe(0);

    const effect = await driver.endEffect({ id: Number(started.id) });
    expect(effect.requests).toEqual([
      { seq: 1, method: "GET", url: "/api/concurrent", status: 204 },
      { seq: 2, method: "GET", url: "/api/first", status: 200 },
      { seq: 3, method: "POST", url: "/api/second", status: 201 },
      { seq: 4, method: "GET", url: "/api/in-flight", failed: true },
      { seq: 5, method: "DELETE", url: "/api/aborted", failed: true },
    ]);
  });

  it("handles synchronous send from readystatechange during open and reuse inside load before stale loadend", async () => {
    const driver = installLycaonDriver();
    const started = driver.beginEffect();

    // 1. Synchronous send triggered inside readystatechange during open().
    const autoSend = new XMLHttpRequest() as unknown as FakeXMLHttpRequest;
    autoSend.addEventListener("readystatechange", () => {
      if (autoSend.readyState === 1 && !autoSend.inFlight && autoSend.url === "/api/auto-send") {
        autoSend.send("auto");
      }
    });
    autoSend.open("POST", "/api/auto-send");
    expect(window.__lycaonPending).toBe(1);
    autoSend.finish(202);
    expect(window.__lycaonPending).toBe(0);

    // 2. Reuse inside load callback before request 1's loadend fires:
    // request 1 keeps its real 200 status and its trailing loadend does not settle request 2.
    const chained = new XMLHttpRequest() as unknown as FakeXMLHttpRequest;
    let secondStarted = false;
    chained.addEventListener("load", () => {
      if (!secondStarted) {
        secondStarted = true;
        chained.open("POST", "/api/chained-2");
        chained.send("step-2");
      }
    });
    chained.open("GET", "/api/chained-1");
    chained.send();
    expect(window.__lycaonPending).toBe(1);
    // finish(200) fires load (starting chained-2), then trailing loadend while
    // chained-2 is still in-flight (readyState=1).
    chained.finish(200);
    expect(window.__lycaonPending).toBe(1);
    chained.finish(204);
    expect(window.__lycaonPending).toBe(0);

    const effect = await driver.endEffect({ id: Number(started.id) });
    if (!Array.isArray(effect.requests)) {
      throw new Error(`expected effect.requests array, got ${typeof effect.requests}`);
    }
    const requests = effect.requests.map((entry) => {
      if (
        typeof entry !== "object" ||
        entry === null ||
        typeof (entry as { seq?: unknown }).seq !== "number" ||
        typeof (entry as { method?: unknown }).method !== "string" ||
        typeof (entry as { url?: unknown }).url !== "string" ||
        typeof (entry as { status?: unknown }).status !== "number"
      ) {
        throw new Error(`unexpected request record shape: ${JSON.stringify(entry)}`);
      }
      return entry as { seq: number; method: string; url: string; status: number };
    });
    expect(
      requests.map(({ method, url, status }) => ({ method, url, status })),
    ).toEqual([
      { method: "POST", url: "/api/auto-send", status: 202 },
      { method: "GET", url: "/api/chained-1", status: 200 },
      { method: "POST", url: "/api/chained-2", status: 204 },
    ]);
    const [first, second, third] = requests;
    if (!first || !second || !third) {
      throw new Error(`expected 3 request records, got ${requests.length}`);
    }
    expect(first.seq).toBeLessThan(second.seq);
    expect(second.seq).toBeLessThan(third.seq);
  });

  it("counts requests_total from the sequence delta across 8, 9, 32, and 33 requests", async () => {
    const driver = installLycaonDriver();
    for (const count of [8, 9, 32, 33]) {
      const started = driver.beginEffect();
      for (let i = 0; i < count; i++) {
        const xhr = new XMLHttpRequest() as unknown as FakeXMLHttpRequest;
        xhr.open("GET", `/api/req-${count}-${i}`);
        xhr.send();
        xhr.finish(200);
      }
      const effect = await driver.endEffect({ id: Number(started.id) });
      const reported = (effect.requests ?? []) as unknown[];
      expect(reported).toHaveLength(Math.min(count, 8));
      expect(effect.requests_total).toBe(count > 8 ? count : undefined);
    }
  });
});

describe("semantic driver visibility and selector resolution", () => {
  afterEach(() => {
    document.body.replaceChildren();
  });

  it("treats visibility:hidden HTML and SVG elements as invisible and resolves a following visible match", () => {
    document.body.innerHTML = `
      <div data-testid="dup" id="hidden-first" style="visibility: hidden">Hidden</div>
      <div data-testid="dup" id="visible-second">Visible</div>
      <span class="item" id="hidden-span" style="visibility: hidden">Hidden span</span>
      <span class="item" id="visible-span">Visible span</span>
      <svg><rect id="hidden-svg" style="visibility: hidden" width="10" height="10"></rect></svg>
    `;
    const hiddenFirst = document.getElementById("hidden-first")!;
    const visibleSecond = document.getElementById("visible-second")!;
    const hiddenSpan = document.getElementById("hidden-span")!;
    const visibleSpan = document.getElementById("visible-span")!;
    const hiddenSvg = document.getElementById("hidden-svg")!;
    for (const el of [hiddenFirst, visibleSecond, hiddenSpan, visibleSpan]) {
      Object.defineProperty(el, "offsetParent", { get: () => document.body });
    }
    hiddenSvg.getClientRects = () => ({ length: 1 }) as unknown as DOMRectList;

    expect(isVisible(hiddenFirst)).toBe(false);
    expect(isVisible(hiddenSvg)).toBe(false);
    expect(isVisible(visibleSecond)).toBe(true);
    expect(byTestid("dup")).toBe(visibleSecond);
    expect(resolve("dup")).toBe(visibleSecond);
    expect(resolve(".item")).toBe(visibleSpan);
  });
});

describe("semantic driver state text", () => {
  afterEach(() => {
    delete window.__lycaonDriver;
    document.body.replaceChildren();
  });

  it("names a field by its label and reports a text area's live value", () => {
    document.body.innerHTML = `
      <label for="note">Release note</label><textarea id="note">first draft</textarea>
      <textarea id="unnamed">initial</textarea>
      <button id="save">Save</button>
    `;
    for (const el of document.querySelectorAll("textarea, button")) {
      Object.defineProperty(el, "offsetParent", { get: () => document.body });
    }
    document.querySelector<HTMLTextAreaElement>("#note")!.value = "typed since";
    document.querySelector<HTMLTextAreaElement>("#unnamed")!.value = "";
    const items = installLycaonDriver().state().interactive as { id: string; name?: string; text?: string }[];
    expect(items.map(({ id, name, text }) => ({ id, name, text }))).toEqual([
      { id: "note", name: "Release note", text: "typed since" },
      { id: "unnamed", name: undefined, text: undefined },
      { id: "save", name: "Save", text: "Save" },
    ]);
  });
});

describe("semantic driver select option identity and disabled guards", () => {
  beforeEach(() => {
    delete window.__lycaonPending;
    delete window.__lycaonMutations;
    delete window.__lycaonRequests;
    delete window.__lycaonDriver;
    document.body.innerHTML = `
      <select data-testid="choice">
        <option value="shared">Alpha</option>
        <option value="shared">Beta</option>
        <option value="dis-opt" disabled>Disabled Option</option>
        <optgroup label="Blocked" disabled>
          <option value="dis-grp">Disabled Group Option</option>
        </optgroup>
        <option value="unique">Unique Enabled</option>
      </select>
      <select data-testid="multi" multiple>
        <option value="shared" selected>First</option>
        <option value="shared">Second</option>
        <option value="other">Other</option>
      </select>
    `;
    for (const select of document.querySelectorAll("select")) {
      Object.defineProperty(select, "offsetParent", { get: () => document.body });
    }
  });

  afterEach(() => {
    delete window.__lycaonPending;
    delete window.__lycaonMutations;
    delete window.__lycaonRequests;
    delete window.__lycaonDriver;
    document.body.replaceChildren();
  });

  it("selects the actual matched option by identity when values are duplicated with distinct labels", async () => {
    const driver = installLycaonDriver();
    const select = document.querySelector<HTMLSelectElement>('[data-testid="choice"]')!;
    let inputEvents = 0;
    let changeEvents = 0;
    select.addEventListener("input", () => inputEvents++);
    select.addEventListener("change", () => changeEvents++);

    const res = await driver.select({ testid: "choice", value: "Beta" });
    expect(res.ok).toBe(true);
    expect(res.selected).toEqual({ value: "shared", label: "Beta", index: 1 });
    expect(select.selectedIndex).toBe(1);
    expect(select.selectedOptions[0]).toBe(select.options[1]);
    expect(inputEvents).toBe(1);
    expect(changeEvents).toBe(1);
  });

  it("replaces earlier active selection on multiple select and reports the matched option identity", async () => {
    const driver = installLycaonDriver();
    const multi = document.querySelector<HTMLSelectElement>('[data-testid="multi"]')!;
    let inputEvents = 0;
    let changeEvents = 0;
    multi.addEventListener("input", () => inputEvents++);
    multi.addEventListener("change", () => changeEvents++);

    expect(multi.selectedIndex).toBe(0);
    const res = await driver.select({ testid: "multi", value: "Second" });
    expect(res.ok).toBe(true);
    expect(res.selected).toEqual({ value: "shared", label: "Second", index: 1 });
    expect([...multi.selectedOptions]).toEqual([multi.options[1]]);
    expect(multi.selectedIndex).toBe(1);
    expect(inputEvents).toBe(1);
    expect(changeEvents).toBe(1);
  });

  it("distinguishes ambiguous and absent options without mutating or dispatching", async () => {
    const driver = installLycaonDriver();
    const select = document.querySelector<HTMLSelectElement>('[data-testid="choice"]')!;
    select.selectedIndex = 4; // Unique Enabled
    let events = 0;
    select.addEventListener("input", () => events++);
    select.addEventListener("change", () => events++);

    const ambiguous = await driver.select({ testid: "choice", value: "shared" });
    expect(ambiguous.ok).toBe(false);
    expect(ambiguous.error).toBe("ambiguous option");
    expect(ambiguous.matches).toEqual([
      { value: "shared", label: "Alpha", disabled: false },
      { value: "shared", label: "Beta", disabled: false },
    ]);
    expect(select.selectedIndex).toBe(4);
    expect(events).toBe(0);

    const absent = await driver.select({ testid: "choice", value: "does-not-exist" });
    expect(absent.ok).toBe(false);
    expect(absent.error).toBe("no matching option");
    expect(select.selectedIndex).toBe(4);
    expect(events).toBe(0);
  });

  it("refuses disabled option and disabled optgroup without mutating or dispatching", async () => {
    const driver = installLycaonDriver();
    const select = document.querySelector<HTMLSelectElement>('[data-testid="choice"]')!;
    select.selectedIndex = 4; // Unique Enabled
    let events = 0;
    select.addEventListener("input", () => events++);
    select.addEventListener("change", () => events++);

    const disabledOpt = await driver.select({ testid: "choice", value: "dis-opt" });
    expect(disabledOpt.ok).toBe(false);
    expect(disabledOpt.error).toBe("option not enabled");
    expect(select.selectedIndex).toBe(4);
    expect(events).toBe(0);

    const disabledGrp = await driver.select({ testid: "choice", value: "dis-grp" });
    expect(disabledGrp.ok).toBe(false);
    expect(disabledGrp.error).toBe("option not enabled");
    expect(select.selectedIndex).toBe(4);
    expect(events).toBe(0);
  });

  it("revalidates control and option after focus handlers mutate them", async () => {
    const driver = installLycaonDriver();
    const select = document.querySelector<HTMLSelectElement>('[data-testid="choice"]')!;
    select.selectedIndex = 4; // Unique Enabled
    let events = 0;
    select.addEventListener("input", () => events++);
    select.addEventListener("change", () => events++);

    // Focus handler disables the requested option before write.
    const disableOptionOnFocus = () => {
      select.options[1]!.disabled = true;
    };
    select.addEventListener("focus", disableOptionOnFocus, { once: true });
    const disabledOnFocus = await driver.select({ testid: "choice", value: "Beta" });
    expect(disabledOnFocus.ok).toBe(false);
    expect(disabledOnFocus.error).toBe("option not enabled");
    expect(select.selectedIndex).toBe(4);
    expect(events).toBe(0);
    select.options[1]!.disabled = false;

    // Focus handler removes the requested option before write.
    select.blur();
    select.addEventListener(
      "focus",
      () => {
        select.options[1]!.remove();
      },
      { once: true },
    );
    const removedOnFocus = await driver.select({ testid: "choice", value: "Beta" });
    expect(removedOnFocus.ok).toBe(false);
    expect(removedOnFocus.error).toBe("no matching option");
    expect(events).toBe(0);

    // Focus handler disables the select control itself before write.
    select.blur();
    select.addEventListener(
      "focus",
      () => {
        select.disabled = true;
      },
      { once: true },
    );
    const disabledControlOnFocus = await driver.select({ testid: "choice", value: "Alpha" });
    expect(disabledControlOnFocus.ok).toBe(false);
    expect(disabledControlOnFocus.error).toBe("control not enabled");
    expect(events).toBe(0);
  });

  it("reports final observed selection when change handlers clear or revert it", async () => {
    const driver = installLycaonDriver();
    const select = document.querySelector<HTMLSelectElement>('[data-testid="choice"]')!;
    select.selectedIndex = 0;

    // Controlled change handler clears selection to -1.
    select.addEventListener(
      "change",
      () => {
        select.selectedIndex = -1;
      },
      { once: true },
    );
    const cleared = await driver.select({ testid: "choice", value: "Beta" });
    expect(cleared.ok).toBe(true);
    expect(cleared.selected).toBeNull();
    expect(select.selectedIndex).toBe(-1);

    // Controlled change handler reverts selection to Alpha (index 0).
    select.addEventListener(
      "change",
      () => {
        select.selectedIndex = 0;
      },
      { once: true },
    );
    const reverted = await driver.select({ testid: "choice", value: "Beta" });
    expect(reverted.ok).toBe(true);
    expect(reverted.selected).toEqual({ value: "shared", label: "Alpha", index: 0 });
    expect(select.selectedIndex).toBe(0);
  });
});
