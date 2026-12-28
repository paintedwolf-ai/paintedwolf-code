// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { installLycaonDriver } from "./page-api.ts";

class FakeXMLHttpRequest extends EventTarget {
  static instances: FakeXMLHttpRequest[] = [];
  static throwOnNextSend: Error | null = null;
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
  }

  send(body?: unknown): void {
    this.sentBodies.push(body);
    if (FakeXMLHttpRequest.throwOnNextSend) {
      const err = FakeXMLHttpRequest.throwOnNextSend;
      FakeXMLHttpRequest.throwOnNextSend = null;
      throw err;
    }
    this.inFlight = true;
  }

  abort(): void {
    if (!this.inFlight) return;
    this.inFlight = false;
    this.status = 0;
    this.dispatchEvent(new Event("loadend"));
  }

  finish(status: number): void {
    this.inFlight = false;
    this.status = status;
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

  it("tracks reused XHR, failed send, reopen in-flight, abort, and concurrent fetch with independent records", async () => {
    const driver = installLycaonDriver();
    const started = driver.beginEffect();

    // 1. Concurrent fetch keeps pending = 1 until it settles.
    const fetchPromise = window.fetch("/api/concurrent");
    expect(window.__lycaonPending).toBe(1);

    // 2. XHR reuse: two sequential requests on the same XHR settle once each with independent records.
    const xhr = new XMLHttpRequest() as unknown as FakeXMLHttpRequest;
    xhr.open("GET", "/api/first");
    expect(window.__lycaonPending).toBe(1);
    xhr.send("body-1");
    expect(xhr.sentBodies).toEqual(["body-1"]);
    expect(window.__lycaonPending).toBe(2);
    xhr.finish(200);
    expect(window.__lycaonPending).toBe(1);

    xhr.open("POST", "/api/second");
    expect(window.__lycaonPending).toBe(1);
    xhr.send("body-2");
    expect(window.__lycaonPending).toBe(2);
    xhr.finish(201);
    // Must not double-decrement below the still-active fetch.
    expect(window.__lycaonPending).toBe(1);

    // 3. Reopen while in-flight settles the prior request once as failed and keeps the new open unsent.
    xhr.open("GET", "/api/in-flight");
    xhr.send();
    expect(window.__lycaonPending).toBe(2);
    xhr.open("GET", "/api/after-reopen");
    expect(window.__lycaonPending).toBe(1);

    // 4. Synchronous failed send settles once as failed and rethrows the original error.
    FakeXMLHttpRequest.throwOnNextSend = new Error("send failed");
    expect(() => xhr.send()).toThrow("send failed");
    expect(window.__lycaonPending).toBe(1);

    // 5. Aborted request settles once as failed.
    xhr.open("DELETE", "/api/aborted");
    xhr.send();
    expect(window.__lycaonPending).toBe(2);
    xhr.abort();
    expect(window.__lycaonPending).toBe(1);

    // 6. Concurrent fetch finishes -> pending returns to 0 and waitIdle resolves.
    fetchResolvers[0]!({ status: 204 } as Response);
    await fetchPromise;
    expect(window.__lycaonPending).toBe(0);

    const effect = await driver.endEffect({ id: Number(started.id) });
    expect(effect.requests).toEqual([
      { seq: 1, method: "GET", url: "/api/concurrent", status: 204 },
      { seq: 2, method: "GET", url: "/api/first", status: 200 },
      { seq: 3, method: "POST", url: "/api/second", status: 201 },
      { seq: 4, method: "GET", url: "/api/in-flight", failed: true },
      { seq: 5, method: "GET", url: "/api/after-reopen", failed: true },
      { seq: 6, method: "DELETE", url: "/api/aborted", failed: true },
    ]);
  });
});

describe("semantic driver select option identity and disabled guards", () => {
  beforeEach(() => {
    delete window.__lycaonPending;
    delete window.__lycaonMutations;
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
    `;
    const select = document.querySelector("select")!;
    Object.defineProperty(select, "offsetParent", { get: () => document.body });
  });

  afterEach(() => {
    delete window.__lycaonPending;
    delete window.__lycaonMutations;
    delete window.__lycaonDriver;
    document.body.replaceChildren();
  });

  it("selects the actual matched option by identity when values are duplicated with distinct labels", async () => {
    const driver = installLycaonDriver();
    const select = document.querySelector("select")!;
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

  it("distinguishes ambiguous and absent options without mutating or dispatching", async () => {
    const driver = installLycaonDriver();
    const select = document.querySelector("select")!;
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
    const select = document.querySelector("select")!;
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
});
