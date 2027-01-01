/** CDP-injected page driver (`window.__lycaonDriver`). */

import {
  type Json,
  type PointerReach,
  type TargetOpts,
  accessibleName,
  describeElement,
  findTarget,
  isDisabled,
  isVisible,
  pointerReach,
  resolve,
  revealForPointer,
  sleep,
  waitUntil,
} from "./core.ts";
import { beginEffect, endEffect, logRequest, noteAimedElement } from "./effect.ts";
import { type RecordOptions, startRecording, stopRecording } from "./recorder.ts";

declare global {
  interface Window {
    __lycaonDriver?: LycaonDriverApi;
    __lycaonPending?: number;
    __lycaonMutations?: number;
  }
}

/** `waited_ms` is how much of `timeout_ms` the document before this one already used. */
export interface WaitBudget {
  timeout_ms?: number;
  waited_ms?: number;
}

/** What an aim needs from its target before the host sends input to the point. */
export type AimRequirement = "receive" | "visible";

export interface LycaonDriverApi {
  state(): Json;
  snapshot(): Json;
  /** Finds, reveals, and hit-tests a target; the host dispatches trusted input at `point`. */
  aim(opts: TargetOpts & WaitBudget & { require?: AimRequirement }): Promise<Json>;
  /** Aims at a fillable field: an input, textarea, or editable region, or one nested in the target. */
  aimField(opts: TargetOpts & WaitBudget): Promise<Json>;
  /** Selects the focused field's contents so typed input replaces them. */
  selectFocusedContents(): Json;
  /** The focused field and its current value. */
  focusedField(): Json;
  /** Waits until a select step's target is on the page. */
  awaitSelect(opts: TargetOpts & WaitBudget): Promise<Json>;
  /** Selects an option now: with no wait in it, its answer is out before a page it navigates is gone. */
  select(opts: TargetOpts & { value: string }): Json;
  /** Pointer reach for each selector's single match, for geometry reports. */
  reach(opts: { selectors: string[] }): Json;
  /** Starts recording what the next drive step changes on the page. */
  beginEffect(): Json;
  /** Reports the recording `id` started: attribute changes, nodes, requests, navigation, focus. */
  endEffect(opts: { id?: number }): Promise<Json>;
  /** Streams timeline telemetry through a host binding until stopped or the document unloads. */
  startRecording(opts: RecordOptions): Json;
  stopRecording(): Json;
  waitFor(opts: { selector?: string; text?: string; gone?: boolean } & WaitBudget): Promise<Json>;
  waitIdle(opts?: WaitBudget & { settle_ms?: number }): Promise<Json>;
}

const DEFAULT_AIM_TIMEOUT_MS = 10_000;
const MAX_FIELD_VALUE_REPORT = 512;

export const MAX_SNAPSHOT_NODES = 1_200;
const MAX_SNAPSHOT_DEPTH = 8;
const MAX_SNAPSHOT_CHILDREN = 30;
const MAX_SNAPSHOT_NAME = 120;
const MAX_TEXT_NODES_INSPECTED = 256;
const MAX_INTERACTIVE_NODES_INSPECTED = 5_000;
const MAX_URL_LENGTH = 2_048;
const MAX_TITLE_LENGTH = 256;

type SnapshotBudget = {
  remaining: number;
  nodeCount: number;
  truncated: boolean;
  minLeft: number;
  minTop: number;
  maxRight: number;
  maxBottom: number;
};

type CompactRect = {
  x: number;
  y: number;
  width: number;
  height: number;
};

function compactRect(el: Element): CompactRect | undefined {
  const box = el.getBoundingClientRect();
  if (!(box.width > 0 || box.height > 0)) return undefined;
  return {
    x: Math.round(box.x),
    y: Math.round(box.y),
    width: Math.round(box.width),
    height: Math.round(box.height),
  };
}

/** Elements whose text never renders: code, styles, and inert templates. */
const NON_RENDERING = new Set(["SCRIPT", "STYLE", "NOSCRIPT", "TEMPLATE"]);

function boundedText(root: Element, maxLength: number): string {
  const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT, {
    acceptNode: (node) =>
      node.parentElement && NON_RENDERING.has(node.parentElement.tagName) ? NodeFilter.FILTER_REJECT : NodeFilter.FILTER_ACCEPT,
  });
  let out = "";
  let inspected = 0;
  while (out.length < maxLength && inspected < MAX_TEXT_NODES_INSPECTED) {
    const node = walker.nextNode();
    if (!node) break;
    inspected++;
    const text = (node.nodeValue ?? "").trim();
    if (!text) continue;
    if (out) out += " ";
    out += text.slice(0, maxLength - out.length);
  }
  return out.slice(0, maxLength);
}

function boundedAccessibleName(el: Element, maxLength: number): string {
  return accessibleName(el, (node) => boundedText(node, maxLength)).slice(0, maxLength);
}

/** What a control shows: a text area's live value, since its child text is only the initial one. */
function shownText(el: Element, maxLength: number): string {
  return el instanceof HTMLTextAreaElement ? el.value.trim().slice(0, maxLength) : boundedText(el, maxLength);
}

function interactiveMap(): { items: Json[]; truncated: boolean } {
  const out: Json[] = [];
  let truncated = false;
  const selector = "button, a, input, textarea, select, [role=button], [role=link], [contenteditable=true], [data-testid]";
  const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_ELEMENT);
  let inspected = 0;
  while (inspected < MAX_INTERACTIVE_NODES_INSPECTED) {
    const node = walker.nextNode();
    if (!node) return { items: out, truncated };
    inspected++;
    if (!(node instanceof Element) || !node.matches(selector)) continue;
    const el = node;
    if (!isVisible(el)) continue;
    const name = boundedAccessibleName(el, 80);
    if (el.id.length > 160) truncated = true;
    out.push({
      tag: el.tagName.toLowerCase(),
      id: el.id.length <= 160 ? el.id || undefined : undefined,
      type: el instanceof HTMLInputElement ? el.type : undefined,
      checked: el instanceof HTMLInputElement && (el.type === "checkbox" || el.type === "radio") ? el.checked : undefined,
      role: el.getAttribute("role") ?? undefined,
      text: shownText(el, 80) || undefined,
      name: name || undefined,
      testid: el.getAttribute("data-testid") || undefined,
      disabled: isDisabled(el),
      rect: compactRect(el),
    });
    if (out.length >= 40) return { items: out, truncated: true };
  }
  return { items: out, truncated: true };
}

function readCompactState(): Json {
  const pending = typeof window.__lycaonPending === "number" ? window.__lycaonPending : 0;
  const interactive = interactiveMap();
  return {
    url: location.href.slice(0, MAX_URL_LENGTH),
    title: document.title.slice(0, MAX_TITLE_LENGTH),
    busy: pending > 0,
    pending_requests: pending,
    document_loading: document.readyState !== "complete" || undefined,
    interactive: interactive.items,
    interactive_truncated: interactive.truncated || undefined,
  };
}

function a11yNode(el: Element, depth: number, budget: SnapshotBudget): Json | null {
  if (depth > MAX_SNAPSHOT_DEPTH || budget.remaining <= 0) {
    budget.truncated = true;
    return null;
  }
  if (!(el instanceof Element)) return null;
  if (!isVisible(el) && el !== document.body) return null;
  budget.remaining--;
  budget.nodeCount++;
  const role = el.getAttribute("role") || el.tagName.toLowerCase();
  const name = boundedAccessibleName(el, MAX_SNAPSHOT_NAME);
  const rect = compactRect(el);
  if (rect) {
    budget.minLeft = Math.min(budget.minLeft, rect.x);
    budget.minTop = Math.min(budget.minTop, rect.y);
    budget.maxRight = Math.max(budget.maxRight, rect.x + rect.width);
    budget.maxBottom = Math.max(budget.maxBottom, rect.y + rect.height);
  }
  const kids: Json[] = [];
  let inspectedChildren = 0;
  for (const child of el.children) {
    if (inspectedChildren >= MAX_SNAPSHOT_CHILDREN || budget.remaining <= 0) {
      budget.truncated = true;
      break;
    }
    inspectedChildren++;
    const n = a11yNode(child, depth + 1, budget);
    if (n) kids.push(n);
  }
  // Children past the bounds are counted, so a partial list never reads as the whole.
  const omitted = el.children.length - inspectedChildren;
  return {
    role,
    name: name || undefined,
    testid: el.getAttribute("data-testid") || undefined,
    rect,
    children: kids.length ? kids : undefined,
    children_omitted: omitted > 0 ? omitted : undefined,
  };
}

function viewportSummary(budget: SnapshotBudget): Json {
  const doc = document.documentElement;
  const body = document.body;
  const width = Math.round(window.innerWidth || doc?.clientWidth || 0);
  const height = Math.round(window.innerHeight || doc?.clientHeight || 0);
  const scrollWidth = Math.max(
    width,
    Math.round(doc?.scrollWidth || 0),
    Math.round(body?.scrollWidth || 0),
    Math.round(budget.maxRight),
  );
  const scrollHeight = Math.max(
    height,
    Math.round(doc?.scrollHeight || 0),
    Math.round(body?.scrollHeight || 0),
    Math.round(budget.maxBottom),
  );
  const overflowX = width > 0 && (scrollWidth > width + 1 || budget.minLeft < -1);
  const overflowY = height > 0 && (scrollHeight > height + 1 || budget.minTop < -1);
  return {
    width,
    height,
    scroll_width: scrollWidth,
    scroll_height: scrollHeight,
    overflow_x: overflowX || undefined,
    overflow_y: overflowY || undefined,
  };
}

export function readSnapshot(): Json {
  const budget: SnapshotBudget = {
    remaining: MAX_SNAPSHOT_NODES,
    nodeCount: 0,
    truncated: false,
    minLeft: 0,
    minTop: 0,
    maxRight: 0,
    maxBottom: 0,
  };
  const tree = a11yNode(document.body, 0, budget);
  return {
    url: location.href.slice(0, MAX_URL_LENGTH),
    title: document.title.slice(0, MAX_TITLE_LENGTH),
    viewport: viewportSummary(budget),
    tree,
    node_count: budget.nodeCount,
    truncated: budget.truncated || undefined,
  };
}

function locatorView(opts: TargetOpts): Json {
  const out: Json = {};
  if (opts.testid) out.testid = opts.testid;
  if (opts.selector) out.selector = opts.selector;
  if (opts.role) out.role = opts.role;
  if (opts.label) out.label = opts.label;
  if (opts.text) out.text = opts.text;
  return out;
}

/** Install network-quiet + DOM-mutation counters used by waitIdle. */
export function installIdleHooks(): void {
  if (typeof window.__lycaonPending === "number") return;
  window.__lycaonPending = 0;
  window.__lycaonMutations = 0;
  const origFetch = window.fetch.bind(window);
  window.fetch = ((...args: Parameters<typeof fetch>) => {
    window.__lycaonPending = (window.__lycaonPending ?? 0) + 1;
    const [input, init] = args;
    const request = input instanceof Request ? input : null;
    const entry = logRequest(init?.method ?? request?.method ?? "GET", request ? request.url : String(input));
    return origFetch(...args)
      .then(
        (response) => {
          entry.status = response.status;
          return response;
        },
        (err: unknown) => {
          entry.failed = true;
          throw err;
        },
      )
      .finally(() => {
        window.__lycaonPending = Math.max(0, (window.__lycaonPending ?? 1) - 1);
      });
  }) as typeof fetch;

  type XhrActiveRequest = {
    entry: ReturnType<typeof logRequest> | null;
    method: string;
    url: string;
    settled: boolean;
    onLoadEnd: () => void;
  };
  type XhrState = {
    method: string;
    url: string;
    active?: XhrActiveRequest;
  };
  const xhrStates = new WeakMap<XMLHttpRequest, XhrState>();
  const ensureEntry = (req: XhrActiveRequest): ReturnType<typeof logRequest> => {
    if (!req.entry) req.entry = logRequest(req.method, req.url);
    return req.entry;
  };
  const settleXhr = (xhr: XMLHttpRequest, req: XhrActiveRequest, forceFailed: boolean): void => {
    if (req.settled) return;
    req.settled = true;
    xhr.removeEventListener("loadend", req.onLoadEnd);
    const state = xhrStates.get(xhr);
    if (state?.active === req) state.active = undefined;
    window.__lycaonPending = Math.max(0, (window.__lycaonPending ?? 1) - 1);
    const entry = ensureEntry(req);
    if (!forceFailed && xhr.status) entry.status = xhr.status;
    else entry.failed = true;
  };

  const OrigOpen = window.XMLHttpRequest.prototype.open;
  const OrigSend = window.XMLHttpRequest.prototype.send;
  window.XMLHttpRequest.prototype.open = function (this: XMLHttpRequest, method: string, url: string | URL, ...rest: unknown[]): void {
    const priorState = xhrStates.get(this);
    const prior = priorState?.active;
    const priorStatus = prior && !prior.settled && this.readyState === 4 ? this.status : 0;
    const nextState: XhrState = { method: String(method), url: String(url) };
    // Publish nextState before OrigOpen so synchronous readystatechange->send sees it.
    xhrStates.set(this, nextState);
    try {
      const result = (OrigOpen as (this: XMLHttpRequest, method: string, url: string | URL, ...rest: unknown[]) => void).call(
        this,
        method,
        url,
        ...rest,
      );
      if (prior && !prior.settled) {
        if (priorStatus) {
          prior.settled = true;
          this.removeEventListener("loadend", prior.onLoadEnd);
          window.__lycaonPending = Math.max(0, (window.__lycaonPending ?? 1) - 1);
          ensureEntry(prior).status = priorStatus;
        } else {
          settleXhr(this, prior, true);
        }
      }
      return result;
    } catch (err) {
      if (priorState) xhrStates.set(this, priorState);
      else xhrStates.delete(this);
      throw err;
    }
  } as typeof XMLHttpRequest.prototype.open;

  window.XMLHttpRequest.prototype.send = function (
    this: XMLHttpRequest,
    body?: Document | XMLHttpRequestBodyInit | null,
  ): void {
    const state = xhrStates.get(this);
    // Unopened XHR or duplicate send while in-flight: delegate without mutating tracking or fabricating a record.
    if (!state || (state.active && !state.active.settled)) {
      return OrigSend.call(this, body);
    }
    const req: XhrActiveRequest = {
      entry: null,
      method: state.method,
      url: state.url,
      settled: false,
      onLoadEnd: () => {
        // Ignore a trailing loadend from a prior request when a reused XHR is mid-flight.
        if (typeof this.readyState === "number" && this.readyState !== 4 && this.readyState !== 0) return;
        settleXhr(this, req, false);
      },
    };
    state.active = req;
    window.__lycaonPending = (window.__lycaonPending ?? 0) + 1;
    this.addEventListener("loadend", req.onLoadEnd);
    const entry = ensureEntry(req);
    try {
      return OrigSend.call(this, body);
    } catch (err) {
      if (!req.settled) {
        req.settled = true;
        this.removeEventListener("loadend", req.onLoadEnd);
        if (state.active === req) state.active = undefined;
        window.__lycaonPending = Math.max(0, (window.__lycaonPending ?? 1) - 1);
        const store = window.__lycaonRequests;
        const log = store?.log;
        if (log) {
          const idx = log.lastIndexOf(entry);
          if (idx !== -1) log.splice(idx, 1);
        }
        if (store && store.seq === entry.seq) {
          store.seq -= 1;
        }
      }
      throw err;
    }
  } as typeof XMLHttpRequest.prototype.send;

  const obs = new MutationObserver(() => {
    window.__lycaonMutations = (window.__lycaonMutations ?? 0) + 1;
  });
  obs.observe(document.documentElement ?? document, {
    childList: true,
    subtree: true,
    attributes: true,
    characterData: true,
  });
}

const EDITABLE_SELECTOR = "input:not([type=hidden]), textarea, [contenteditable=''], [contenteditable=true]";

function isEditable(el: Element): boolean {
  return (
    el instanceof HTMLTextAreaElement ||
    (el instanceof HTMLInputElement && el.type !== "hidden") ||
    (el instanceof HTMLElement && el.isContentEditable)
  );
}

function reachFailure(reach: PointerReach): Json {
  switch (reach.state) {
    case "covered":
      return { error: "target obscured", obscured_by: reach.covered_by };
    case "clipped":
      return { error: "target clipped", clipped_by: reach.clipped_by };
    case "outside_viewport":
      return { error: "target outside viewport" };
    default:
      return { error: "target not rendered" };
  }
}

/** Waits for element to be visible/enabled, reveals it, and resolves target input point. */
async function aimAt(
  opts: TargetOpts & WaitBudget,
  require: AimRequirement,
  pick: (el: HTMLElement) => HTMLElement | null,
): Promise<Json> {
  const timeoutMs = opts.timeout_ms ?? DEFAULT_AIM_TIMEOUT_MS;
  const start = Date.now() - (opts.waited_ms ?? 0);
  const deadline = start + timeoutMs;
  let last: Json = { error: "target not found" };
  while (Date.now() < deadline) {
    const found = findTarget(opts);
    const el = found ? pick(found) : null;
    if (!found) {
      last = { error: "target not found" };
    } else if (!el) {
      last = { error: "not a fillable field" };
    } else if (!isVisible(el)) {
      last = { error: "target not visible" };
    } else if (isDisabled(el)) {
      last = { error: "control not enabled" };
    } else {
      noteAimedElement(el);
      const reach = revealForPointer(el);
      if (reach.state === "receives" || (require === "visible" && reach.state === "covered")) {
        const box = el.getBoundingClientRect();
        return {
          ok: true,
          point: reach.point,
          reach,
          target: describeElement(el),
          rect: { x: box.x, y: box.y, width: box.width, height: box.height },
        };
      }
      last = reachFailure(reach);
    }
    await sleep(100);
  }
  return { ok: false, ...last, deadline_ms: timeoutMs, elapsed_ms: Date.now() - start, deadline_expired: true, locators: locatorView(opts), state: readCompactState() };
}

export function installLycaonDriver(): LycaonDriverApi {
  installIdleHooks();
  if (window.__lycaonDriver) return window.__lycaonDriver;

  const api: LycaonDriverApi = {
    state: () => readCompactState(),
    snapshot: () => readSnapshot(),

    aim: (opts) => aimAt(opts, opts.require ?? "receive", (el) => el),

    aimField: (opts) =>
      aimAt(opts, "receive", (el) => (isEditable(el) ? el : el.querySelector<HTMLElement>(EDITABLE_SELECTOR) ?? null)),

    selectFocusedContents() {
      const el = document.activeElement;
      if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement) {
        el.select();
        return { ok: true, empty: el.value === "" };
      }
      if (el instanceof HTMLElement && el.isContentEditable) {
        const range = document.createRange();
        range.selectNodeContents(el);
        const selection = window.getSelection();
        selection?.removeAllRanges();
        selection?.addRange(range);
        return { ok: true, empty: (el.textContent ?? "") === "" };
      }
      return { ok: false, error: "no focused field" };
    },

    focusedField() {
      const el = document.activeElement;
      if (!(el instanceof HTMLElement) || !isEditable(el)) return { editable: false };
      const value = el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement ? el.value : el.textContent ?? "";
      return {
        editable: true,
        field: describeElement(el),
        value: value.slice(0, MAX_FIELD_VALUE_REPORT),
        value_truncated: value.length > MAX_FIELD_VALUE_REPORT || undefined,
      };
    },

    async awaitSelect(opts) {
      const found = await waitUntil(() => !!findTarget(opts), {
        timeoutMs: opts.timeout_ms ?? DEFAULT_AIM_TIMEOUT_MS,
        waitedMs: opts.waited_ms,
        label: "select target",
      });
      if (found.ok) return found;
      return { ...found, error: "select target not found", locators: locatorView(opts), state: readCompactState() };
    },

    select(opts) {
      const target = findTarget(opts);
      if (!target) {
        return { ok: false, error: "select target not found", locators: locatorView(opts), state: readCompactState() };
      }
      const el = target instanceof HTMLSelectElement ? target : target.querySelector("select");
      if (!(el instanceof HTMLSelectElement)) {
        return { ok: false, error: "not a select control", locators: locatorView(opts), state: readCompactState() };
      }
      if (isDisabled(el)) {
        return { ok: false, error: "control not enabled", locators: locatorView(opts), state: readCompactState() };
      }
      noteAimedElement(el);
      const isOptionDisabled = (o: HTMLOptionElement): boolean =>
        o.disabled || Boolean(o.closest("optgroup[disabled]")) || o.matches(":disabled");
      const allOptions = [...el.options];
      const want = opts.value.trim().toLowerCase();
      const byValue = allOptions.filter((o) => o.value === opts.value);
      const matches = byValue.length > 0 ? byValue : allOptions.filter((o) => o.label.trim().toLowerCase() === want);
      if (matches.length === 0) {
        return {
          ok: false,
          error: "no matching option",
          options: allOptions.slice(0, 20).map((o) => ({ value: o.value, label: o.label, disabled: isOptionDisabled(o) })),
          locators: locatorView(opts),
          state: readCompactState(),
        };
      }
      if (matches.length > 1) {
        return {
          ok: false,
          error: "ambiguous option",
          matches: matches.slice(0, 20).map((o) => ({ value: o.value, label: o.label, disabled: isOptionDisabled(o) })),
          locators: locatorView(opts),
          state: readCompactState(),
        };
      }
      const option = matches[0]!;
      if (isOptionDisabled(option)) {
        return {
          ok: false,
          error: "option not enabled",
          option: { value: option.value, label: option.label },
          locators: locatorView(opts),
          state: readCompactState(),
        };
      }
      el.focus();
      if (!el.isConnected || isDisabled(el)) {
        return { ok: false, error: "control not enabled", locators: locatorView(opts), state: readCompactState() };
      }
      const postFocusOptions = [...el.options];
      if (!postFocusOptions.includes(option)) {
        return {
          ok: false,
          error: "no matching option",
          options: postFocusOptions.slice(0, 20).map((o) => ({ value: o.value, label: o.label, disabled: isOptionDisabled(o) })),
          locators: locatorView(opts),
          state: readCompactState(),
        };
      }
      if (isOptionDisabled(option)) {
        return {
          ok: false,
          error: "option not enabled",
          option: { value: option.value, label: option.label },
          locators: locatorView(opts),
          state: readCompactState(),
        };
      }
      if (el.multiple) {
        for (const candidate of postFocusOptions) {
          candidate.selected = candidate === option;
        }
      } else {
        option.selected = true;
      }
      el.dispatchEvent(new Event("input", { bubbles: true }));
      el.dispatchEvent(new Event("change", { bubbles: true }));
      const selectedEl = el.selectedIndex >= 0 ? (el.options[el.selectedIndex] ?? null) : null;
      return {
        ok: true,
        selected: selectedEl
          ? { value: selectedEl.value, label: selectedEl.label, index: selectedEl.index }
          : null,
        state: readCompactState(),
      };
    },

    beginEffect: () => beginEffect(),
    endEffect: (opts) => endEffect(opts),

    startRecording: (opts) => startRecording(opts),
    stopRecording: () => stopRecording(),

    reach(opts) {
      return {
        elements: opts.selectors.map((selector) => {
          let el: Element | null = null;
          try {
            el = document.querySelector(selector);
          } catch {
            el = null;
          }
          return { selector, reach: el ? pointerReach(el) : { state: "not_rendered" } };
        }),
      };
    },

    async waitFor(opts) {
      const timeoutMs = opts.timeout_ms ?? 30_000;
      let present: () => boolean;
      let label: string;
      if (opts.selector) {
        present = () => !!resolve(opts.selector!);
        label = `selector ${opts.selector}`;
      } else if (opts.text) {
        present = () => (document.body.innerText ?? "").includes(opts.text!);
        label = `text "${opts.text}"`;
      } else {
        return { ok: false, error: "wait_for requires selector or text" };
      }
      if (opts.gone) {
        return waitUntil(() => !present(), { timeoutMs, waitedMs: opts.waited_ms, label: `${label} to be gone` });
      }
      return waitUntil(present, { timeoutMs, waitedMs: opts.waited_ms, label });
    },

    async waitIdle(opts = {}) {
      const timeoutMs = opts.timeout_ms ?? 30_000;
      const settleMs = opts.settle_ms ?? 400;
      let lastMut = window.__lycaonMutations ?? 0;
      return waitUntil(
        () => {
          const pending = window.__lycaonPending ?? 0;
          if (pending > 0 || document.readyState !== "complete") return false;
          const mut = window.__lycaonMutations ?? 0;
          if (mut !== lastMut) {
            lastMut = mut;
            return false;
          }
          return true;
        },
        { timeoutMs, settleMs, waitedMs: opts.waited_ms, label: "idle" },
      ).then((r) => ({ ...r, state: readCompactState() }));
    },
  };

  window.__lycaonDriver = api;
  return api;
}
