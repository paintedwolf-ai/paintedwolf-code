import { disclosureToggle, expectSameCollapsedFace } from "../../test/transcript-disclosure-fixture.ts";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { createStore } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { SCANS_LIVE_REFRESH_MAX_MS, SCANS_LIVE_REFRESH_MS } from "../../lib/scan-display.ts";
import type { SecurityFullPass, SecurityOverview, WorkflowExplainMeta, WorkflowRun } from "../../api/types.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { resetSurfaceQueriesForTests } from "../../ui/surface-query.ts";
import { WORKFLOW_EXPLAIN_NAME, WorkflowExplainChicklet } from "./WorkflowExplainChicklet.tsx";

const meta: WorkflowExplainMeta = {
  phase_id: "ingest",
  summary: "A full security scan runs first",
  body: "The review starts from real scanner results.",
  progress: { full_pass: { assessment_id: "pass-1", project_id: "project-1" } },
};

const runningPass = {
  assessment_id: "pass-1",
  requested_at: "2026-09-27T10:00:00Z",
  trigger: "phase_enter",
  members: [
    { scanner_id: "gitleaks", phase: "started", scan: { id: "s1", status: "complete", categories: ["secret"] } },
    {
      scanner_id: "opengrep",
      phase: "started",
      scan: { id: "s2", status: "running", categories: ["sast"], progress: { chunks: 40, completed: 14, files: 18412 } },
    },
  ],
} as unknown as SecurityFullPass;

function overview(fields: Partial<SecurityOverview>): SecurityOverview {
  return { scanners: [], ...fields } as unknown as SecurityOverview;
}

function mount(phase: string, security: SecurityOverview) {
  const [state, setState] = createStore({
    workflowRuns: [{ id: "run-1", session_id: "s1", current_phase: phase, status: "running" } as WorkflowRun],
    latestCodeScan: undefined,
  });
  const client = { getProjectSecurity: vi.fn(async () => security) };
  render(() => (
    <WorkflowExplainChicklet
      meta={meta}
      runId="run-1"
      sessionId="s1"
      entryKey="explain-1"
      client={client}
      appStore={{ state } as unknown as AppStore}
    />
  ));
  return { client, setState };
}

describe("WorkflowExplainChicklet", () => {
  beforeEach(() => resetSurfaceQueriesForTests());

  it("draws the tool chicklet with the pass's scanner count", async () => {
    const { client } = mount("ingest", overview({ running: runningPass }));
    const chicklet = screen.getByTestId("workflow-explain-chicklet");
    expect(chicklet.classList.contains("den-tool-part")).toBe(true);
    expect(chicklet.getAttribute("data-expanded") === "true").toBe(false);
    expect(chicklet.querySelector(".den-tool-part-name")?.textContent).toBe(WORKFLOW_EXPLAIN_NAME);
    expect(chicklet.getAttribute("data-status")).toBe("running");
    await waitFor(() => expect(screen.getByTestId("workflow-explain-state").textContent).toBe("1 of 2 scanners done"));
    expect(client.getProjectSecurity).toHaveBeenCalledWith("project-1");
  });

  it("expands to the note and the Security page's progress rows", async () => {
    mount("ingest", overview({ running: runningPass }));
    fireEvent.click(disclosureToggle(screen.getByTestId("workflow-explain-chicklet")));
    await waitFor(() => expect(screen.getByTestId("workflow-explain-progress")).toBeTruthy());
    expect(screen.getByTestId("workflow-explain-body").textContent).toContain(meta.body);
    const readouts = screen.getAllByTestId("scans-full-scan-readout").map((node) => node.textContent);
    expect(readouts).toContain("14 of 40 chunks · 18,412 files");
  });

  it("settles when the run leaves the phase and stops reading progress while closed", () => {
    const { client } = mount("plan", overview({ last_full: runningPass }));
    const chicklet = screen.getByTestId("workflow-explain-chicklet");
    expect(chicklet.getAttribute("data-status")).toBe("done");
    expect(client.getProjectSecurity).not.toHaveBeenCalled();
  });

  it("shows a topology phase's workers from the run, without reading the security overview", async () => {
    const [state] = createStore({
      workflowRuns: [{
        id: "run-1", session_id: "s1", current_phase: "hunt", status: "running",
        ui: {
          current_phase_label: "Hunting bugs",
          topology_legs: [
            { id: "hunt_correctness", stage: "hunt_correctness", phase_id: "hunt", label: "Correctness hunt", status: "complete" },
            { id: "hunt_edges", stage: "hunt_edges", phase_id: "hunt", label: "Edge case hunt", status: "running" },
          ],
        },
      } as WorkflowRun],
      latestCodeScan: undefined,
    });
    const client = { getProjectSecurity: vi.fn() };
    render(() => (
      <WorkflowExplainChicklet
        meta={{ phase_id: "hunt", summary: "Workers hunt for bugs in parallel", body: "Why.", progress: { topology: { stages: ["hunt_correctness", "hunt_edges"] } } }}
        runId="run-1"
        entryKey="explain-hunt"
        client={client}
        appStore={{ state } as unknown as AppStore}
      />
    ));
    expect(screen.getByTestId("workflow-explain-state").textContent).toBe("1 of 2 workers done");
    fireEvent.click(disclosureToggle(screen.getByTestId("workflow-explain-chicklet")));
    await waitFor(() => expect(screen.getByTestId("workflow-explain-legs")).toBeTruthy());
    expect(screen.getByTestId("workflow-explain-legs").textContent).toContain("Edge case hunt");
    expect(client.getProjectSecurity).not.toHaveBeenCalled();
  });

  it("drops the bars once a newer pass replaced the one it names", async () => {
    mount("plan", overview({ last_full: { ...runningPass, assessment_id: "pass-2" } }));
    fireEvent.click(disclosureToggle(screen.getByTestId("workflow-explain-chicklet")));
    await waitFor(() => expect(screen.getByTestId("workflow-explain-body").textContent).toContain(meta.body));
    expect(screen.queryByTestId("workflow-explain-progress")).toBeNull();
  });
});

describe("WorkflowExplainChicklet polling and settlement lifecycle", () => {
  beforeEach(() => resetSurfaceQueriesForTests());
  afterEach(() => {
    cleanup();
    vi.useRealTimers();
  });

  const settledPass = {
    assessment_id: "pass-1",
    requested_at: "2026-09-27T10:00:00Z",
    trigger: "phase_enter",
    members: [
      { scanner_id: "gitleaks", phase: "started", scan: { id: "s1", status: "complete", categories: ["secret"] } },
      { scanner_id: "opengrep", phase: "started", scan: { id: "s2", status: "complete", categories: ["sast"] } },
    ],
  } as unknown as SecurityFullPass;

  it("stops polling and scan-subscription refreshes when a live phase settles while closed", async () => {
    vi.useFakeTimers();
    const scanListeners = new Set<() => void>();
    const [state, setState] = createStore({
      workflowRuns: [{ id: "run-1", session_id: "s1", current_phase: "ingest", status: "running" } as WorkflowRun],
      latestCodeScan: undefined,
    });
    const getProjectSecurity = vi.fn(async () => overview({ running: runningPass }));
    render(() => (
      <WorkflowExplainChicklet
        meta={meta}
        runId="run-1"
        sessionId="s1"
        entryKey="explain-live-closed"
        client={{ getProjectSecurity }}
        appStore={{
          state,
          subscribeCodeScans: (cb: () => void) => {
            scanListeners.add(cb);
            return () => scanListeners.delete(cb);
          },
        } as unknown as AppStore}
      />
    ));

    await vi.advanceTimersByTimeAsync(0);
    expect(getProjectSecurity).toHaveBeenCalledTimes(1);

    await vi.advanceTimersByTimeAsync(SCANS_LIVE_REFRESH_MS + 10);
    const afterPoll = getProjectSecurity.mock.calls.length;
    expect(afterPoll).toBeGreaterThan(1);

    for (const cb of scanListeners) cb();
    await vi.advanceTimersByTimeAsync(0);
    const afterLiveScan = getProjectSecurity.mock.calls.length;
    expect(afterLiveScan).toBeGreaterThan(afterPoll);

    setState((draft) => { draft.workflowRuns[0]!.current_phase = "plan"; });
    await vi.advanceTimersByTimeAsync(SCANS_LIVE_REFRESH_MAX_MS * 2);
    for (const cb of scanListeners) cb();
    await vi.advanceTimersByTimeAsync(0);
    expect(getProjectSecurity).toHaveBeenCalledTimes(afterLiveScan);
  });

  it("stops polling when settled while open while retaining the open disclosure progress", async () => {
    vi.useFakeTimers();
    const scanListeners = new Set<() => void>();
    const [state, setState] = createStore({
      workflowRuns: [{ id: "run-1", session_id: "s1", current_phase: "ingest", status: "running" } as WorkflowRun],
      latestCodeScan: undefined,
    });
    const getProjectSecurity = vi.fn(async () => overview({ running: runningPass }));
    render(() => (
      <WorkflowExplainChicklet
        meta={meta}
        runId="run-1"
        sessionId="s1"
        entryKey="explain-live-open"
        client={{ getProjectSecurity }}
        appStore={{
          state,
          subscribeCodeScans: (cb: () => void) => {
            scanListeners.add(cb);
            return () => scanListeners.delete(cb);
          },
        } as unknown as AppStore}
      />
    ));

    fireEvent.click(disclosureToggle(screen.getByTestId("workflow-explain-chicklet")));
    await vi.advanceTimersByTimeAsync(0);
    const callsBeforeSettle = getProjectSecurity.mock.calls.length;

    setState((draft) => { draft.workflowRuns[0]!.current_phase = "plan"; });
    await vi.advanceTimersByTimeAsync(SCANS_LIVE_REFRESH_MAX_MS * 2);
    for (const cb of scanListeners) cb();
    await vi.advanceTimersByTimeAsync(0);
    expect(getProjectSecurity).toHaveBeenCalledTimes(callsBeforeSettle);
    expect(screen.queryByTestId("workflow-explain-progress")).not.toBeNull();
  });

  it("ignores a late in-flight response after closed settlement and converges on newer refreshes", async () => {
    let resolveClosed!: (v: SecurityOverview) => void;
    const closedReq = new Promise<SecurityOverview>((res) => { resolveClosed = res; });
    const [stateA, setStateA] = createStore({
      workflowRuns: [{ id: "run-1", session_id: "s1", current_phase: "ingest", status: "running" } as WorkflowRun],
      latestCodeScan: undefined,
    });
    const getProjectSecurityA = vi.fn(() => closedReq);
    const viewA = render(() => (
      <WorkflowExplainChicklet
        meta={meta}
        runId="run-1"
        sessionId="s1"
        entryKey="explain-late-closed"
        client={{ getProjectSecurity: getProjectSecurityA }}
        appStore={{ state: stateA } as unknown as AppStore}
      />
    ));
    await waitFor(() => expect(getProjectSecurityA).toHaveBeenCalledTimes(1));
    setStateA((draft) => { draft.workflowRuns[0]!.current_phase = "plan"; });
    resolveClosed(overview({ running: runningPass }));
    await Promise.resolve();
    await Promise.resolve();
    expect(screen.queryByTestId("workflow-explain-state")).toBeNull();
    viewA.unmount();

    resetSurfaceQueriesForTests();
    let resolveFirst!: (v: SecurityOverview) => void;
    let resolveSecond!: (v: SecurityOverview) => void;
    const firstReq = new Promise<SecurityOverview>((res) => { resolveFirst = res; });
    const secondReq = new Promise<SecurityOverview>((res) => { resolveSecond = res; });
    let callCount = 0;
    const scanListeners = new Set<() => void>();
    const [stateB] = createStore({
      workflowRuns: [{ id: "run-1", session_id: "s1", current_phase: "ingest", status: "running" } as WorkflowRun],
      latestCodeScan: undefined,
    });
    const getProjectSecurityB = vi.fn(() => (++callCount === 1 ? firstReq : secondReq));
    render(() => (
      <WorkflowExplainChicklet
        meta={meta}
        runId="run-1"
        sessionId="s1"
        entryKey="explain-revision-order"
        client={{ getProjectSecurity: getProjectSecurityB }}
        appStore={{
          state: stateB,
          subscribeCodeScans: (cb: () => void) => {
            scanListeners.add(cb);
            return () => scanListeners.delete(cb);
          },
        } as unknown as AppStore}
      />
    ));
    await waitFor(() => expect(getProjectSecurityB).toHaveBeenCalledTimes(1));
    for (const cb of scanListeners) cb();
    resolveFirst(overview({ running: runningPass }));
    await waitFor(() => expect(getProjectSecurityB).toHaveBeenCalledTimes(2));
    resolveSecond(overview({ running: settledPass }));
    await waitFor(() => expect(screen.getByTestId("workflow-explain-state").textContent).toBe("2 of 2 scanners done"));
  });

  it("cancels polling and unsubscribes from code scans on unmount while in flight", async () => {
    vi.useFakeTimers();
    let resolveReq!: (v: SecurityOverview) => void;
    const req = new Promise<SecurityOverview>((res) => { resolveReq = res; });
    const scanListeners = new Set<() => void>();
    const [state] = createStore({
      workflowRuns: [{ id: "run-1", session_id: "s1", current_phase: "ingest", status: "running" } as WorkflowRun],
      latestCodeScan: undefined,
    });
    const getProjectSecurity = vi.fn(() => req);
    const { unmount } = render(() => (
      <WorkflowExplainChicklet
        meta={meta}
        runId="run-1"
        sessionId="s1"
        entryKey="explain-unmount"
        client={{ getProjectSecurity }}
        appStore={{
          state,
          subscribeCodeScans: (cb: () => void) => {
            scanListeners.add(cb);
            return () => scanListeners.delete(cb);
          },
        } as unknown as AppStore}
      />
    ));

    await vi.advanceTimersByTimeAsync(0);
    expect(getProjectSecurity).toHaveBeenCalledTimes(1);
    expect(scanListeners.size).toBe(1);

    unmount();
    expect(scanListeners.size).toBe(0);

    resolveReq(overview({ running: runningPass }));
    await vi.advanceTimersByTimeAsync(SCANS_LIVE_REFRESH_MAX_MS * 2);
    expect(getProjectSecurity).toHaveBeenCalledTimes(1);
  });
});

describe("WorkflowExplainChicklet under the WebKitGTK AT-SPI workaround", () => {
  it("shows the same collapsed chicklet", async () => {
    await expectSameCollapsedFace(() => {
      resetSurfaceQueriesForTests();
      mount("ingest", overview({ running: runningPass }));
      return { card: () => screen.queryByTestId("workflow-explain-chicklet"), unmount: cleanup };
    }, (face) => face.includes("scanners"));
  });
});
