// @vitest-environment node
import { readFileSync } from "node:fs";
import { createRequire } from "node:module";
import { type Context, runInContext } from "node:vm";
import { expect, it } from "vitest";
import type { LycaonDriverApi } from "./page-api.ts";

type EmbeddedWindow = {
  document: Document;
  EventTarget: typeof EventTarget;
  Event: typeof Event;
  DOMException: typeof DOMException;
  XMLHttpRequest: unknown;
  fetch: unknown;
  __lycaonDriver?: LycaonDriverApi;
  __lycaonPending?: number;
  __lycaonMutations?: number;
  close(): void;
};

type JsdomInstance = {
  window: EmbeddedWindow;
  getInternalVMContext(): Context;
};

type JsdomModule = {
  JSDOM: new (html: string, opts: { runScripts: "outside-only"; url: string }) => JsdomInstance;
};

const { JSDOM } = createRequire(import.meta.url)("jsdom") as JsdomModule;
const BUNDLE_PATH = "../lycaon/internal/browser/embed/semantic_driver.js";

function createFreshRealm(html: string): JsdomInstance {
  const dom = new JSDOM(html, { runScripts: "outside-only", url: "http://127.0.0.1/" });
  dom.window.fetch = () => Promise.resolve({ status: 200 });
  return dom;
}

function evalBundleInRealm(dom: JsdomInstance): void {
  const bundle = readFileSync(BUNDLE_PATH, "utf8");
  runInContext(bundle, dom.getInternalVMContext(), { filename: "semantic_driver.js" });
}

it("the embedded driver preserves observed control identity and checked state", () => {
  const dom = createFreshRealm('<input id="task" value="private"><input id="done" type="checkbox">');
  try {
    const win = dom.window;
    win.document.querySelectorAll("input").forEach((input) => {
      Object.defineProperty(input, "offsetParent", { get: () => win.document.body });
    });
    evalBundleInRealm(dom);
    const state = win.__lycaonDriver?.state();
    expect(state).toMatchObject({
      interactive: [
        { id: "task", type: "text" },
        { id: "done", type: "checkbox", checked: false },
      ],
    });
    expect(JSON.stringify(state)).not.toContain("private");
    const snap = win.__lycaonDriver?.snapshot();
    expect(snap).toHaveProperty("viewport");
  } finally {
    dom.window.close();
  }
});

it("the embedded driver tracks XHR on send, finishes cleanly, and enforces select guards in a fresh realm", async () => {
  const dom = createFreshRealm(`
    <select data-testid="embed-select">
      <option value="dup">First</option>
      <option value="dup">Second</option>
      <optgroup label="Disabled" disabled>
        <option value="blocked">Blocked</option>
      </optgroup>
    </select>
  `);
  try {
    const win = dom.window;

    class RealmFakeXHR extends win.EventTarget {
      readyState = 0;
      status = 0;
      inFlight = false;
      open(_method: string, _url: string | URL): void {
        this.inFlight = false;
        this.status = 0;
        this.readyState = 1;
        this.dispatchEvent(new win.Event("readystatechange"));
      }
      send(): void {
        if (this.readyState !== 1 || this.inFlight) {
          throw new win.DOMException("InvalidStateError", "InvalidStateError");
        }
        this.inFlight = true;
      }
      finish(status: number): void {
        this.inFlight = false;
        this.status = status;
        this.readyState = 4;
        this.dispatchEvent(new win.Event("load"));
        this.dispatchEvent(new win.Event("loadend"));
      }
    }

    win.XMLHttpRequest = RealmFakeXHR;
    win.fetch = () => Promise.resolve({ status: 200 });

    const select = win.document.querySelector("select")!;
    Object.defineProperty(select, "offsetParent", { get: () => win.document.body });

    evalBundleInRealm(dom);
    const driver = win.__lycaonDriver!;

    // Unsent open does not hold idle; send increments pending and finish records request.
    const started = driver.beginEffect();
    const XhrCtor = win.XMLHttpRequest as new () => RealmFakeXHR;
    const xhr = new XhrCtor();
    xhr.open("GET", "/embed-xhr");
    expect(win.__lycaonPending).toBe(0);
    xhr.send();
    expect(win.__lycaonPending).toBe(1);
    xhr.finish(200);
    expect(win.__lycaonPending).toBe(0);
    const effect = await driver.endEffect({ id: Number(started.id) });
    expect(effect.requests).toEqual([{ seq: 1, method: "GET", url: "/embed-xhr", status: 200 }]);

    // Option identity selection and disabled optgroup guard.
    const picked = await driver.select({ testid: "embed-select", value: "Second" });
    expect(picked.ok).toBe(true);
    expect(select.selectedIndex).toBe(1);
    expect(select.selectedOptions[0]).toBe(select.options[1]);

    const refused = await driver.select({ testid: "embed-select", value: "blocked" });
    expect(refused.ok).toBe(false);
    expect(refused.error).toBe("option not enabled");
    expect(select.selectedIndex).toBe(1);

    // Controlled change handler clearing selection reports null instead of claiming the requested option.
    select.addEventListener(
      "change",
      () => {
        select.selectedIndex = -1;
      },
      { once: true },
    );
    const cleared = await driver.select({ testid: "embed-select", value: "First" });
    expect(cleared.ok).toBe(true);
    expect(cleared.selected).toBeNull();
  } finally {
    dom.window.close();
  }
});
