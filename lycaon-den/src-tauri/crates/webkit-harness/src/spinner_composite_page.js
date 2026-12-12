// Page-side driver for the composer spinner composite scenario.
window.__spinnerComposite = {
  step: "",
  elements: 0,
  woke: false,

  async start(sleepSeconds) {
    const h = window.__harness;
    this.step = "connect";
    for (let i = 0; i < 600 && !(h.state().connected === true && h.state().view !== "loading"); i++) {
      await new Promise((r) => setTimeout(r, 100));
    }
    this.step = "open project";
    await h.openProject("Harness");
    this.step = "manual model";
    await h.llm.manual();
    this.step = "new session";
    await h.newSession();
    this.step = "send prompt";
    await h.sendPrompt("Watch the build");
    this.step = "await model turn";
    let pending;
    for (let i = 0; i < 6 && !pending?.pending; i++) pending = await h.llm.pending(10000);
    if (!pending?.pending) throw new Error("no pending model turn");
    this.step = "respond with command";
    const reply = await h.llm.respond({
      toolCalls: [{
        id: "call_spinner_composite",
        name: "command",
        args: { command: `perl -e "sleep ${sleepSeconds}"`, until_complete: true },
      }],
    });
    if (reply?.ok === false) throw new Error(`respond: ${reply.error}`);
    this.step = "parked or running";
    // The host wakes the turn once the command finishes; settle that run.
    (async () => {
      for (;;) {
        const next = await h.llm.pending(30000);
        if (next?.pending) {
          this.woke = true;
          await h.llm.respond({ text: "Done." });
          return;
        }
      }
    })();
    return true;
  },

  sample() {
    const spinner = document.querySelector('[data-testid="thinking-spinner"]');
    const hidden = document.visibilityState !== "visible";
    if (!spinner) return JSON.stringify({ present: false, woke: this.woke, hidden });
    if (!spinner.__spinnerCompositeId) spinner.__spinnerCompositeId = ++this.elements;
    const r = spinner.getBoundingClientRect();
    return JSON.stringify({
      present: true,
      woke: this.woke,
      hidden,
      element: spinner.__spinnerCompositeId,
      rect: { x: r.x, y: r.y, width: r.width, height: r.height },
      // The box grows and shrinks with the turn; its centre moves only with layout.
      centre: `${(r.x + r.width / 2).toFixed(2)},${(r.y + r.height / 2).toFixed(2)}`,
      running: spinner.getAnimations().some((a) => a.playState === "running"),
      visible: !hidden && r.width > 0 && r.height > 0,
      label: document.querySelector(".den-composer-activity-label")?.textContent ?? "",
    });
  },

  // Harness-only load: blocks this page's main thread `onMs` at a time.
  busy(onMs, offMs) {
    const cycle = () => {
      const end = performance.now() + onMs;
      while (performance.now() < end) {
        // Spin.
      }
      this.busyTimer = setTimeout(cycle, offMs);
    };
    this.busyTimer = setTimeout(cycle, 0);
    return true;
  },

  stopBusy() {
    clearTimeout(this.busyTimer);
    return true;
  },

  fillComposer(text) {
    window.__harness.fill("chat-composer", text);
    return true;
  },

  // Opening and closing transcript disclosures moves content above the composer.
  toggleTranscript() {
    const headers = document.querySelectorAll('[data-testid="chat-stream"] .den-transcript-disclosure-header');
    for (const header of headers) header.click();
    return headers.length;
  },
};
