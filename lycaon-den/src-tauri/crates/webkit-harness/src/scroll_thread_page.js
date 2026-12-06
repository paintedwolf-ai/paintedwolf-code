// Page side of the scroll-thread invariants, evaluated in the harness Den.
window.__scrollThread = {
  stream() {
    const sessionId = this.sessionId;
    return sessionId ? document.querySelector(`[data-testid="chat-stream"][data-session-id="${CSS.escape(sessionId)}"]`) : null;
  },

  async admitTranscript(options) {
    const result = await __harness.goto("scroll-transcript", options);
    if (result?.ok !== true || !result.sessionId || !result.lastMessageId) {
      throw new Error(`scroll transcript admission: ${JSON.stringify(result)}`);
    }
    this.sessionId = result.sessionId;
    const delivered = () => this.stream()?.querySelector(`[data-msg-id="${CSS.escape(result.lastMessageId)}"]`);
    for (let i = 0; i < 60 && !delivered(); i++) {
      await new Promise((resolve) => setTimeout(resolve, 250));
    }
    if (!delivered()) {
      throw new Error(`admitted transcript tail did not mount: ${JSON.stringify({
        lastMessageId: result.lastMessageId,
        state: __harness.state(), transcript: __harness.transcript(),
        stream: this.stream()?.innerHTML,
      })}`);
    }
  },

  /** A chat long enough to scroll, ending in a turn with tool cards. */
  async seed() {
    const t0 = performance.now();
    // A seed that stalls reports the last step it reached.
    const mark = (step) => { this.progress = `${step} at ${Math.round(performance.now() - t0)} ms`; };
    mark("waiting for the harness API");
    for (let i = 0; i < 120 && !window.__harness; i++) await new Promise((r) => setTimeout(r, 250));
    if (!window.__harness) throw new Error("harness API missing");
    // Driver steps report failure as { ok: false } rather than throwing.
    const must = async (label, result) => {
      const r = await result;
      if (r?.ok !== true) {
        const composer = document.querySelector('[data-testid="chat-composer"]');
        throw new Error(`${label}: ${r?.error ?? JSON.stringify(r)}; composer reads "${composer?.getAttribute("placeholder") ?? "missing"}"`);
      }
      return r;
    };
    mark("opening the project");
    await must("open project", __harness.openProject("Harness"));
    mark("opening a session");
    await must("new session", __harness.newSession());
    mark("admitting the transcript fixture");
    await this.admitTranscript({ turns: 5, activity: true });
    mark("settling transcript geometry");
    await new Promise((r) => setTimeout(r, 1000));
    return this.stream().querySelectorAll(".transcript-viewport-row").length;
  },

  /**
   * Extends the chat by `turns` answers of varied shape (prose, lists, code), so it is long
   * enough to virtualize and rows mount away from their estimates. Returns the scroll extent.
   */
  async extend(turns) {
    await this.admitTranscript({ turns, start: 5 });
    await new Promise((r) => setTimeout(r, 1500));
    return this.stream().scrollHeight;
  },

  /**
   * Records what the main thread sees and does from here on: scroll events with the extent at
   * each, and every offset Den writes. A failing check prints it.
   */
  journal() {
    const v = this.stream();
    if (!this.entries) {
      this.entries = [];
      const t0 = performance.now();
      const log = (entry) => {
        this.entries.push(`${Math.round(performance.now() - t0)}ms ${entry}`);
        if (this.entries.length > 6000) this.entries.splice(0, this.entries.length - 6000);
      };
      this.log = log;
      const origInfo = console.info.bind(console);
      console.info = (...args) => {
        if (typeof args[0] === "string" && args[0].startsWith("[den:scroll]")) {
          log(args.join(" "));
        }
        return origInfo(...args);
      };
      v.addEventListener("scroll", () => log(`scroll top=${v.scrollTop} height=${v.scrollHeight}`), { passive: true, capture: true });
      v.addEventListener("wheel", (e) => log(`wheel dy=${e.deltaY}`), { passive: true, capture: true });
      const top = Object.getOwnPropertyDescriptor(Element.prototype, "scrollTop");
      Object.defineProperty(v, "scrollTop", {
        configurable: true,
        get() { return top.get.call(this); },
        set(value) { log(`write top=${value} (was ${top.get.call(this)}, height=${this.scrollHeight})`); top.set.call(this, value); },
      });
      const by = v.scrollBy.bind(v);
      v.scrollBy = (...args) => { log(`write by=${JSON.stringify(args)}`); return by(...args); };
      const rowHeights = new Map();
      let lastSignature = "";
      const snapshot = (why, always) => {
        const hold = v.querySelector("[data-scrollport-extent-hold]");
        const box = v.getBoundingClientRect().height;
        const changed = [];
        const seen = new Set();
        for (const row of v.querySelectorAll(".transcript-viewport-row, .den-transcript-virtual-runway")) {
          const key = row.dataset.msgId ?? row.dataset.timeRow ?? row.dataset.transcriptTail ?? `runway-${row.dataset.transcriptRunway}`;
          seen.add(key);
          const h = Math.round(row.getBoundingClientRect().height * 10) / 10;
          const before = rowHeights.get(key);
          if (before === undefined) changed.push(`+${key.slice(0, 13)}=${h}`);
          else if (Math.abs(h - before) >= 1) changed.push(`${key.slice(0, 13)} ${before}>${h}`);
          rowHeights.set(key, h);
        }
        for (const key of [...rowHeights.keys()]) {
          if (seen.has(key)) continue;
          changed.push(`-${key.slice(0, 13)}=${rowHeights.get(key)}`);
          rowHeights.delete(key);
        }
        const signature = `top=${top.get.call(v)} height=${v.scrollHeight} client=${v.clientHeight} box=${box} hold=${hold ? hold.style.height : "none"} hover=${this.hovered()}`;
        if (!always && signature === lastSignature && changed.length === 0) return;
        lastSignature = signature;
        log(`${why} ${signature} rows[${changed.join(", ")}]`);
      };
      new MutationObserver((records) => {
        const touched = records.some((record) =>
          (record.target instanceof Element && record.target.hasAttribute("data-scrollport-extent-hold")) ||
          [...record.addedNodes, ...record.removedNodes].some((node) => node instanceof Element && node.hasAttribute("data-scrollport-extent-hold")));
        if (touched) snapshot("hold-write", true);
      }).observe(v, { subtree: true, childList: true, attributes: true, attributeFilter: ["style"] });
      const frame = () => { snapshot("frame", false); requestAnimationFrame(frame); };
      requestAnimationFrame(frame);
    }
    return this.entries.splice(0).join("\n");
  },

  /** What the main thread holds: offset, extent, and the viewport's box in window CSS pixels. */
  geometry() {
    const v = this.stream();
    const r = v.getBoundingClientRect();
    return {
      top: v.scrollTop,
      height: v.scrollHeight,
      client: v.clientHeight,
      width: v.clientWidth,
      left: r.left,
      rectTop: r.top,
      rectWidth: r.width,
      rectHeight: r.height,
    };
  },

  /**
   * Makes the newest row re-measure on each scroll near the end while wheel input arrives, so the
   * range grows and contracts at its end under the stream, as rows mounting at their estimates do.
   */
  flapTail(on) {
    const v = this.stream();
    if (this.flap) {
      v.removeEventListener("scroll", this.flap);
      v.removeEventListener("wheel", this.flap.wheel, true);
      this.flap.row.style.paddingBottom = "";
      this.flap = undefined;
    }
    if (!on) return true;
    const row = [...v.querySelectorAll(".transcript-viewport-row")].at(-1);
    if (!row) return false;
    let n = 0;
    let wheelAt = -Infinity;
    const flap = () => {
      // Rows settle once the reader stops; they do not re-measure against Den's own writes.
      if (performance.now() - wheelAt > 100) return;
      if (v.scrollTop < v.scrollHeight - v.clientHeight - 600) return;
      n += 1;
      row.style.paddingBottom = n % 2 ? "60px" : "0px";
      this.log?.(`flap ${row.style.paddingBottom}`);
    };
    flap.row = row;
    flap.wheel = () => { wheelAt = performance.now(); };
    v.addEventListener("wheel", flap.wheel, { passive: true, capture: true });
    v.addEventListener("scroll", flap, { passive: true });
    this.flap = flap;
    return true;
  },

  /** Collapsed activity updates must not move a reader already following the tail. */
  async updateCollapsedActivity() {
    const v = this.stream();
    const card = [...v.querySelectorAll(".den-activity-span:not([open])")].at(-1);
    const name = card?.querySelector(".den-activity-span-name");
    if (!name) throw new Error("collapsed activity missing");
    const text = name.textContent;
    const failures = [];
    const initial = v.scrollTop;
    try {
      for (let update = 0; update < 60; update++) {
        name.textContent = `Updated action ${String(update).padStart(2, "0")}`;
        await new Promise(requestAnimationFrame);
        if (Math.abs(v.scrollTop - initial) > 1) {
          failures.push(`update ${update}: offset ${v.scrollTop}, expected ${initial}`);
        }
      }
    } finally {
      name.textContent = text;
    }
    return failures;
  },

  /** Grows the newest row every frame for `ms`, as a streaming reply does. */
  streamTail(ms) {
    const row = [...this.stream().querySelectorAll(".transcript-viewport-row")].at(-1);
    if (!row) return false;
    const body = document.createElement("div");
    row.append(body);
    const end = performance.now() + ms;
    const grow = () => {
      body.style.height = `${(parseFloat(body.style.height) || 0) + 6}px`;
      this.log?.(`stream +6 height=${this.stream().scrollHeight}`);
      if (performance.now() < end) requestAnimationFrame(grow);
      else setTimeout(() => body.remove(), 2000);
    };
    requestAnimationFrame(grow);
    return true;
  },

  /**
   * Arms every mounted row to settle once, `delta` px from the height it holds now, the first time
   * it lies wholly above the reader during a scroll, as a row mounting at its estimate does while
   * the reader scrolls up into it. Negative settles shorter. Each settle moves the reader the same
   * way, so an offset lost to one is never repaid by the next. `0` disarms and restores the rows.
   */
  settleAbove(delta) {
    const v = this.stream();
    if (this.above) {
      v.removeEventListener("scroll", this.above);
      for (const row of this.above.rows) row.style.paddingTop = "";
      this.above = undefined;
    }
    if (!delta) return true;
    const rows = new Set(v.querySelectorAll(".transcript-viewport-row"));
    // Rows that settle shorter mount tall, before any glide starts.
    if (delta < 0) for (const row of rows) row.style.paddingTop = `${-delta}px`;
    const pending = new Set(rows);
    const above = () => {
      const top = v.getBoundingClientRect().top;
      const row = [...pending].filter((r) => r.isConnected && r.getBoundingClientRect().bottom < top).at(-1);
      if (!row) return;
      pending.delete(row);
      row.style.paddingTop = delta < 0 ? "" : `${delta}px`;
      this.log?.(`settle above ${delta}px`);
    };
    above.rows = rows;
    v.addEventListener("scroll", above, { passive: true });
    this.above = above;
    return true;
  },

  /** Deepest element currently matching `:hover`, or `"none"`. */
  hovered() {
    const el = [...document.querySelectorAll(":hover")].at(-1);
    if (!el) return "none";
    const cls = typeof el.className === "string" ? el.className.trim().split(/\s+/)[0] : "";
    return cls ? `${el.tagName.toLowerCase()}.${cls}` : el.tagName.toLowerCase();
  },

  /**
   * Pads the top of the transcript so the tail sits `px` further down without pushing
   * the newest header out of view; `0` removes the pad.
   */
  padTail(px) {
    if (px <= 0) {
      this.pad?.remove();
      this.pad = undefined;
      return true;
    }
    const row = this.stream().querySelector(".transcript-viewport-row");
    if (!row) return false;
    this.pad ??= document.createElement("div");
    if (this.pad.parentElement !== row) row.prepend(this.pad);
    this.pad.style.height = `${px}px`;
    return true;
  },

  /** Finds the newest activity section shell and toggle, or a named section (`"middle"` | `"last"`) in the newest activity group. */
  sectionTarget(which) {
    const v = this.stream();
    if (!v) return null;
    if (!which) {
      const shell = [...v.querySelectorAll(".den-activity-span")].at(-1);
      const toggle = shell?.querySelector(":scope > .den-transcript-disclosure-header");
      return shell && toggle ? { shell, toggle, section: "activities" } : null;
    }
    const group = [...v.querySelectorAll('[data-testid="activity-group-card"]')].at(-1);
    const sections = [...(group?.querySelectorAll(":scope > [data-activity-group-section]") ?? [])];
    const host = which === "middle" ? sections.at(-2) : sections.at(-1);
    const shell = host?.querySelector("[data-transcript-disclosure]") ?? null;
    const toggle = shell?.querySelector(
      ":scope > .den-transcript-disclosure-header, :scope > .den-transcript-disclosure-toggle, .den-transcript-disclosure-toggle",
    );
    return shell && toggle
      ? { shell, toggle, section: host?.dataset.activityGroupSection ?? which }
      : null;
  },

  /** Collapses any open inner disclosures inside the target section so its header stays in view. */
  collapseInnerDisclosures(which) {
    const target = this.sectionTarget(which);
    if (!target) return 0;
    const inner = [...target.shell.querySelectorAll('[aria-expanded="true"]')]
      .filter((el) => el !== target.toggle);
    for (const el of inner) el.click();
    return inner.length;
  },

  /** The target section header's press point in viewport pixels, and whether it is open. */
  sectionPoint(which) {
    const v = this.stream();
    const target = this.sectionTarget(which);
    if (!v || !target) return null;
    const vr = v.getBoundingClientRect();
    const el = target.toggle;
    const r = el.getBoundingClientRect();
    const x = r.left + 40;
    const y = r.top + r.height / 2;
    const hit = document.elementFromPoint(x, y);
    const hitLabel = hit
      ? (typeof hit.className === "string" && hit.className.trim()
        ? `${hit.tagName.toLowerCase()}.${hit.className.trim().split(/\s+/)[0]}`
        : hit.tagName.toLowerCase())
      : "none";
    return {
      x,
      y,
      section: target.section,
      open: el.getAttribute("aria-expanded") === "true",
      inView: r.top >= vr.top + 4 && r.bottom <= vr.bottom - 4,
      hit: hitLabel,
    };
  },

  /** Presses the header of the target section when it is in the wanted state. */
  pressSection(wantOpen, which) {
    const v = this.stream();
    const target = this.sectionTarget(which);
    if (!v || !target) return "no section";
    const vr = v.getBoundingClientRect();
    const { shell, toggle: el, section } = target;
    const open = el.getAttribute("aria-expanded") === "true";
    if (open !== wantOpen) return `already ${open ? "open" : "closed"}`;
    const r = el.getBoundingClientRect();
    const init = { bubbles: true, cancelable: true, detail: 1, clientX: r.left + 40, clientY: r.top + r.height / 2, view: window };
    this.log?.(`press section=${section} open=${open} headerTop=${Math.round(r.top - vr.top)} inView=${r.top > vr.top && r.bottom < vr.bottom} shell=${Math.round(shell.getBoundingClientRect().height)} entries=${shell.dataset.count ?? shell.dataset.files ?? "?"}`);
    el.dispatchEvent(new PointerEvent("pointerdown", { ...init, pointerType: "mouse" }));
    el.dispatchEvent(new MouseEvent("mousedown", init));
    el.dispatchEvent(new PointerEvent("pointerup", { ...init, pointerType: "mouse" }));
    el.dispatchEvent(new MouseEvent("mouseup", init));
    el.dispatchEvent(new MouseEvent("click", init));
    return `${open ? "close" : "open"} ${el.textContent.trim().replace(/\s+/g, " ").slice(0, 40)}`;
  },

  /**
   * Starts a live manual turn held open at the LLM gate whose activity group has three sections
   * (approvals, files with 3 edits, activities with 6 tool calls).
   */
  async startLiveThreeSectionTurn() {
    await __harness.llm.manual();
    const sent = await __harness.sendPrompt("Update probe-1.txt, probe-2.txt, probe-3.txt and inspect them.");
    if (sent?.ok !== true) throw new Error(`sendPrompt failed: ${JSON.stringify(sent)}`);
    await __harness.llm.pending(30_000);
    const held = await __harness.goto("checkpoint-held", { command: "git push origin main" });
    if (held?.ok !== true) throw new Error(`checkpoint-held failed: ${JSON.stringify(held)}`);
    // Load and call `update_progress` first so the host's work-tracking guard admits file writes.
    await __harness.llm.respond({
      toolCalls: [{ name: "request_tools", args: { need: "update_progress" } }],
    });
    await __harness.llm.pending(30_000);
    await __harness.llm.respond({
      toolCalls: [{
        name: "update_progress",
        args: { replace: [{ label: "Write three probe files" }, { label: "Inspect the probe files" }] },
      }],
    });
    await __harness.llm.pending(30_000);
    await __harness.llm.respond({
      toolCalls: [
        { name: "command", args: { command: "printf 'probe line 1\\nprobe line 2\\nprobe line 3\\n' > probe-1.txt" } },
        { name: "command", args: { command: "printf 'probe line 1\\nprobe line 2\\nprobe line 3\\n' > probe-2.txt" } },
        { name: "command", args: { command: "printf 'probe line 1\\nprobe line 2\\nprobe line 3\\n' > probe-3.txt" } },
        { name: "command", args: { command: "cat probe-1.txt" } },
        { name: "command", args: { command: "cat probe-2.txt" } },
        { name: "command", args: { command: "cat probe-3.txt" } },
      ],
    });
    // Park the turn on its follow-up LLM step so the transcript ends in a running turn.
    await __harness.llm.pending(30_000);
    for (let i = 0; i < 60; i++) {
      const group = [...(this.stream()?.querySelectorAll('[data-testid="activity-group-card"]') ?? [])].at(-1);
      const sections = [...(group?.querySelectorAll(":scope > [data-activity-group-section]") ?? [])]
        .map((el) => el.dataset.activityGroupSection);
      if (sections.length >= 3) {
        return JSON.stringify({
          sections,
          running: Boolean(document.querySelector('[data-testid="thinking-indicator"]')),
        });
      }
      await new Promise((r) => setTimeout(r, 200));
    }
    const group = [...(this.stream()?.querySelectorAll('[data-testid="activity-group-card"]') ?? [])].at(-1);
    const sections = [...(group?.querySelectorAll(":scope > [data-activity-group-section]") ?? [])]
      .map((el) => el.dataset.activityGroupSection);
    throw new Error(
      `live turn activity group did not reach 3 sections (got ${JSON.stringify(sections)}; transcript=${JSON.stringify(__harness.transcript())})`,
    );
  },

  /** Finishes the held manual turn so subsequent scenarios run on an idle session. */
  async finishLiveTurn() {
    await __harness.llm.respond({ text: "Probe complete." });
    await __harness.waitForIdle(30_000);
    return true;
  },

  /** A pointer-shaped press on the newest visible disclosure; returns its label. */
  pressNewestDisclosure() {
    const v = this.stream();
    const vr = v.getBoundingClientRect();
    const el = [...v.querySelectorAll("summary, [aria-expanded]")]
      .filter((e) => {
        const r = e.getBoundingClientRect();
        return r.top > vr.top && r.bottom < vr.bottom;
      })
      .at(-1);
    if (!el) return "none";
    const r = el.getBoundingClientRect();
    const init = { bubbles: true, cancelable: true, detail: 1, clientX: r.left + 40, clientY: r.top + r.height / 2, view: window };
    el.dispatchEvent(new PointerEvent("pointerdown", { ...init, pointerType: "mouse" }));
    el.dispatchEvent(new MouseEvent("mousedown", init));
    el.dispatchEvent(new PointerEvent("pointerup", { ...init, pointerType: "mouse" }));
    el.dispatchEvent(new MouseEvent("mouseup", init));
    el.dispatchEvent(new MouseEvent("click", init));
    return el.textContent.trim().replace(/\s+/g, " ").slice(0, 40);
  },
};
true;
