import { describe, expect, it, vi } from "vitest";
import type { ProjectBackgroundProcess, ProjectRemovalAssessment, ProjectRemovalRequest, ProjectRemovalResult } from "../../api/types.ts";
import { LycaonApiError } from "../../api/http.ts";
import { BackendTransportError } from "../../platform/connection/request-connectivity.ts";
import { createProjectRemoval } from "./project-removal.ts";
import { noticeFromUnknown } from "../../notices/notice-model.ts";
import { APP_SCOPE } from "../../notices/notice-scope.ts";

const assessment: ProjectRemovalAssessment = {project_id:"p", assessment_token:"review", extension_revision:"device", complete:true, checks:[], extensions:[{pack_id:"acme/one",disposition:"eligible",reasons:[]}]};
const result: ProjectRemovalResult = {operation_id:"op",project_id:"p",project_state:"deleted",cleanup_state:"removed",extensions:["acme/one"],reason:"",failure_code:"",documents:0,sessions:0,workers:0,overlays:0};
function setup() {
  let id = 0;
  const client = {assessProjectRemoval:vi.fn(async(_id: string)=>assessment),createProjectRemoval:vi.fn(async(_id: string, _request: ProjectRemovalRequest)=>result),getProjectRemoval:vi.fn(async(_id: string, _operationId: string)=>result),cancelProjectRemoval:vi.fn(async(_id: string, _operationId: string)=>result)};
  const confirm = vi.fn(async(_request: import("../../platform/interaction/confirm-dialog.ts").ConfirmDestructiveRequest)=>true);
  const review = vi.fn(async (_assessment: ProjectRemovalAssessment | null): Promise<string[] | null> => ["acme/one"]);
  const prepare = vi.fn(async()=>{});
  const retire = vi.fn(async()=>{});
  const report = vi.fn();
  const notify = vi.fn();
  const extensionsChanged = vi.fn();
  const progress = vi.fn();
  const pause = vi.fn(async (_unanswered: number) => {});
  const remove = createProjectRemoval({client:()=>client,confirm,review,prepare,retire,report,notify,extensionsChanged,progress,pause,operationId:()=>`op-${++id}`});
  return {client,confirm,review,prepare,retire,report,notify,extensionsChanged,progress,pause,remove};
}
describe("project removal controller",()=>{
  it("serializes bulk reviews and shares completion for duplicate requests", async () => {
    const f = setup();
    let resolve!: (ids: string[] | null) => void;
    f.review.mockImplementationOnce(() => new Promise((done) => { resolve = done; }));
    const first = f.remove("p");
    expect(f.remove("p")).toBe(first);
    const next = f.remove("q");
    await vi.waitFor(() => expect(f.review).toHaveBeenCalledOnce());
    expect(f.client.assessProjectRemoval).toHaveBeenCalledTimes(1);
    resolve(null);
    await Promise.all([first, next]);
    expect(f.client.createProjectRemoval).toHaveBeenCalledTimes(1);
    expect(f.client.createProjectRemoval).toHaveBeenCalledWith("q", expect.anything());
  });
  it("submits only the host-assessed selection and retires after the host result",async()=>{
    const f=setup();
    await f.remove("p");
    expect(f.client.createProjectRemoval).toHaveBeenCalledWith("p",{operation_id:"op-1",assessment_token:"review",remove_extensions:["acme/one"],force:false});
    expect(f.retire).toHaveBeenCalledWith("p");
    expect(f.extensionsChanged).toHaveBeenCalledOnce();
  });
  it("keeps extensions when the person declines cleanup",async()=>{
    const f=setup();f.review.mockResolvedValue([]);
    await f.remove("p");
    expect(f.client.createProjectRemoval).toHaveBeenCalledWith("p",expect.objectContaining({remove_extensions:[]}));
  });
  it("confirms single deletion via review even when there are no extensions", async () => {
    const f = setup();
    f.client.assessProjectRemoval.mockResolvedValueOnce({ ...assessment, extensions: [] });
    f.review.mockResolvedValueOnce([]);
    await f.remove("p");
    expect(f.review).toHaveBeenCalledWith(expect.objectContaining({ extensions: [] }), "p");
    expect(f.client.createProjectRemoval).toHaveBeenCalledWith("p", expect.objectContaining({ remove_extensions: [] }));
  });
  it("skips redundant review for confirmed bulk deletion when there are no extensions", async () => {
    const f = setup();
    f.client.assessProjectRemoval.mockResolvedValueOnce({ ...assessment, extensions: [] });
    await f.remove("p", { confirmed: true });
    expect(f.review).not.toHaveBeenCalled();
    expect(f.client.createProjectRemoval).toHaveBeenCalledWith("p", expect.objectContaining({ remove_extensions: [] }));
  });
  it("still reviews confirmed bulk deletion when running commands could not be read", async () => {
    const f = setup();
    f.client.assessProjectRemoval.mockResolvedValueOnce({ ...assessment, extensions: [], background_processes_state: "unknown" });
    f.review.mockResolvedValueOnce(null);
    await f.remove("p", { confirmed: true });
    expect(f.review).toHaveBeenCalledOnce();
    expect(f.client.createProjectRemoval).not.toHaveBeenCalled();
  });
  it("still reviews confirmed bulk deletion when extensions are present", async () => {
    const f = setup();
    f.review.mockResolvedValueOnce(["acme/one"]);
    await f.remove("p", { confirmed: true });
    expect(f.review).toHaveBeenCalledWith(expect.objectContaining({ extensions: expect.any(Array) }), "p");
    expect(f.client.createProjectRemoval).toHaveBeenCalledWith("p", expect.objectContaining({ remove_extensions: ["acme/one"] }));
  });
  it("never turns unknown evidence into a removable selection",async()=>{
    const f=setup();f.client.assessProjectRemoval.mockResolvedValue({...assessment,complete:false,extensions:[{pack_id:"acme/one",disposition:"unknown",reasons:[{code:"incomplete_project_evidence",subject_id:""}]}],checks:[{project_id:"other",name:"Other",state:"unknown",revision:"",reason:"manifest_unreadable"}]});
    f.review.mockResolvedValue([]);
    await f.remove("p");
    expect(f.client.createProjectRemoval).toHaveBeenCalledWith("p",expect.objectContaining({remove_extensions:[]}));
    expect(f.review).toHaveBeenCalledWith(expect.objectContaining({complete:false}), "p");
  });
  it("does not retire or force a busy project after cancellation",async()=>{
    const f=setup();f.client.createProjectRemoval.mockResolvedValue({...result,project_state:"retained",cleanup_state:"retained",failure_code:"root_busy",dependents_digest:"digest",documents:2});
    f.confirm.mockResolvedValueOnce(false);
    await f.remove("p");
    expect(f.client.createProjectRemoval).toHaveBeenCalledOnce();
    expect(f.retire).not.toHaveBeenCalled();
  });
  it("records a distinct explicitly forced request",async()=>{
    const f=setup();f.client.createProjectRemoval.mockResolvedValueOnce({...result,project_state:"retained",cleanup_state:"retained",failure_code:"root_busy",dependents_digest:"digest",workers:1}).mockResolvedValueOnce(result);
    await f.remove("p");
    expect(f.client.createProjectRemoval).toHaveBeenLastCalledWith("p",expect.objectContaining({force:true,operation_id:"op-2"}));
  });
  it("names what a forced removal left and lets the person try again",async()=>{
    const f=setup();
    const busy={...result,project_state:"retained",cleanup_state:"retained",failure_code:"root_busy",dependents_digest:"digest"} as const;
    f.client.createProjectRemoval.mockResolvedValueOnce({...busy,workers:2}).mockResolvedValueOnce({...busy,overlays:1,documents:2,merged_files:["asked.txt"]}).mockResolvedValueOnce({...result,merged_files:["asked.txt","later.txt"]});
    await f.remove("p");
    const asked=f.confirm.mock.calls.map(([question])=>question);
    expect(asked).toHaveLength(2);
    expect(asked[0]?.okLabel).not.toBe(asked[1]?.okLabel);
    expect(asked[0]?.message).not.toContain("asked.txt");
    expect(asked[1]?.message).toContain("asked.txt");
    expect(asked[1]?.message).not.toContain("later.txt");
    expect(f.notify).toHaveBeenCalledOnce();
    expect(f.notify.mock.calls[0]?.[0].message).toContain("later.txt");
    expect(f.notify.mock.calls[0]?.[0].message).not.toContain("asked.txt");
    expect(f.client.createProjectRemoval.mock.calls.map(([,request])=>[request.force,request.operation_id])).toEqual([[false,"op-1"],[true,"op-2"],[true,"op-3"]]);
    expect(f.retire).toHaveBeenCalledOnce();
  });
  it.each([false, true])("distinguishes result states before following the project deletion answer %s", async (answer) => {
    const questions = new Set<string>();
    for (const left of [
      { overlays: 1 }, { overlays: 1, failed_overlays: 1 }, { overlays: 1, canceled_overlays: 1 },
      { overlays: 3, failed_overlays: 1, canceled_overlays: 1 },
    ]) {
      const f = setup();
      f.confirm.mockResolvedValue(answer);
      f.client.createProjectRemoval
        .mockResolvedValueOnce({ ...result, project_state: "retained", cleanup_state: "retained", failure_code: "root_busy", dependents_digest: "digest", ...left })
        .mockResolvedValueOnce(result);
      await f.remove("p");
      expect(f.confirm).toHaveBeenCalledOnce();
      const question = f.confirm.mock.calls[0]?.[0].message ?? "";
      expect(question).toContain(String(left.overlays));
      expect(questions.has(question)).toBe(false);
      questions.add(question);
      expect(f.client.createProjectRemoval.mock.calls.map(([, request]) => request.force)).toEqual(answer ? [false, true] : [false]);
      expect(f.retire).toHaveBeenCalledTimes(answer ? 1 : 0);
    }
  });
  it("reads a recorded result after the mutation response is lost",async()=>{
    const f=setup();f.client.createProjectRemoval.mockRejectedValueOnce(new Error("offline"));
    await f.remove("p");
    expect(f.client.getProjectRemoval).toHaveBeenCalledWith("p","op-1");
    expect(f.retire).toHaveBeenCalledOnce();
  });
  it("keeps the operation identity when both responses are lost",async()=>{
    const f=setup();f.client.createProjectRemoval.mockRejectedValueOnce(new Error("offline"));f.client.getProjectRemoval.mockRejectedValueOnce(new Error("offline"));
    await f.remove("p");
    await f.remove("p");
    expect(f.client.createProjectRemoval).toHaveBeenCalledOnce();
    expect(f.client.getProjectRemoval.mock.calls).toEqual([["p","op-1"],["p","op-1"]]);
    expect(f.client.assessProjectRemoval).toHaveBeenCalledOnce();
    expect(f.retire).toHaveBeenCalledOnce();
    expect(f.report).toHaveBeenCalledWith(expect.objectContaining({ cause: expect.any(Error) }));
    expect(noticeFromUnknown(f.report.mock.calls[0]?.[0], APP_SCOPE)).toMatchObject({ code: "project_removal_unconfirmed", scope: APP_SCOPE });
  });
  it.each(["project_removal_not_found","project_not_found"] as const)("reviews and asks anew when a forced removal is unknown to the host (%s)",async(code)=>{
    const f=setup();
    const busy={...result,project_state:"retained",cleanup_state:"retained",failure_code:"root_busy",dependents_digest:"digest",workers:1} as const;
    f.client.createProjectRemoval.mockResolvedValueOnce(busy).mockRejectedValueOnce(new Error("offline")).mockResolvedValueOnce(busy);
    f.client.getProjectRemoval.mockRejectedValue(new LycaonApiError("unknown",404,code));
    await f.remove("p");
    expect(f.report).toHaveBeenCalledOnce();
    await f.remove("p");
    expect(f.client.createProjectRemoval.mock.calls.map(([,request])=>[request.force,request.operation_id])).toEqual([[false,"op-1"],[true,"op-2"],[false,"op-3"],[true,"op-4"]]);
    expect(f.review).toHaveBeenCalledTimes(2);
    expect(f.confirm).toHaveBeenCalledTimes(2);
    expect(f.retire).toHaveBeenCalledOnce();
  });
  it.each([true, false])("reports unseen files from a lost removal before renewed consent (%s)", async (continueRemoval) => {
    const f = setup();
    const busy = { ...result, project_state: "retained", cleanup_state: "retained", failure_code: "root_busy", dependents_digest: "digest", workers: 1 } as const;
    f.client.createProjectRemoval
      .mockResolvedValueOnce({ ...busy, merged_files: ["asked.txt"] })
      .mockRejectedValueOnce(new Error("offline"))
      .mockResolvedValueOnce(result);
    f.client.getProjectRemoval
      .mockRejectedValueOnce(new Error("offline"))
      .mockResolvedValueOnce({ ...busy, merged_files: ["asked.txt", "later.txt"] });
    await f.remove("p");
    expect(f.report).toHaveBeenCalledOnce();
    f.review.mockResolvedValueOnce(continueRemoval ? [] : null);
    await f.remove("p");
    expect(f.notify).toHaveBeenCalledOnce();
    expect(f.notify.mock.calls[0]?.[0].message).toContain("later.txt");
    expect(f.notify.mock.calls[0]?.[0].message).not.toContain("asked.txt");
    expect(f.notify.mock.invocationCallOrder[0]).toBeLessThan(f.review.mock.invocationCallOrder[1]!);
    const attempts = f.client.createProjectRemoval.mock.calls.map(([, request]) => [request.force, request.operation_id]);
    expect(attempts).toEqual(continueRemoval
      ? [[false, "op-1"], [true, "op-2"], [false, "op-3"]]
      : [[false, "op-1"], [true, "op-2"]]);
    expect(f.review).toHaveBeenCalledTimes(2);
    expect(f.confirm).toHaveBeenCalledOnce();
    expect(f.retire).toHaveBeenCalledTimes(continueRemoval ? 1 : 0);
  });
  it("follows the removal that already runs",async()=>{
    const f=setup();
    f.client.createProjectRemoval.mockResolvedValueOnce({...result,operation_id:"running",project_state:"unknown",progress:{phase:"chats",completed:0,total:1}});
    f.client.getProjectRemoval.mockRejectedValueOnce(new Error("offline")).mockResolvedValueOnce(result);
    await f.remove("p");
    await f.remove("p");
    expect(f.client.getProjectRemoval.mock.calls).toEqual([["p","running"],["p","running"]]);
    expect(f.client.createProjectRemoval).toHaveBeenCalledOnce();
    expect(f.retire).toHaveBeenCalledOnce();
  });
  it("reports cleanup failure while applying successful project deletion",async()=>{
    const f=setup();f.client.createProjectRemoval.mockResolvedValue({...result,cleanup_state:"failed",reason:"Cleanup failed"});
    await f.remove("p");
    expect(f.retire).toHaveBeenCalledOnce();
    expect(f.notify).toHaveBeenCalledWith(expect.objectContaining({message:"Cleanup failed",severity:"warning"}));
  });
  it("requires a fresh review after the host rejects stale evidence",async()=>{
    const f=setup();f.client.createProjectRemoval.mockRejectedValueOnce(new LycaonApiError("stale",409,"project_removal_assessment_changed"));
    await f.remove("p");
    await f.remove("p");
    expect(f.client.assessProjectRemoval).toHaveBeenCalledTimes(2);
    expect(f.client.getProjectRemoval).not.toHaveBeenCalled();
  });
  it("lists running commands on busy project removal and refreshes review if the running set changes before admission", async () => {
    const f = setup();
    const bg1 = {
      process_id: "bg_1",
      project_id: "p",
      session_id: "s-1",
      session_title: "Chat 1",
      session_archived: false,
      command: "python3 -m http.server 8000",
      working_dir: ".",
      started_at: "2026-10-30T12:00:00Z",
      running: true,
      ports: ["127.0.0.1:8000"],
    };
    const bg2 = {
      ...bg1,
      process_id: "bg_2",
      command: "npm run dev",
      ports: ["127.0.0.1:5173"],
    };
    f.client.assessProjectRemoval.mockResolvedValueOnce({ ...assessment, background_processes: [bg1] });
    f.review.mockResolvedValue(["acme/one"]);
    f.client.createProjectRemoval
      .mockResolvedValueOnce({
        ...result,
        project_state: "retained",
        cleanup_state: "retained",
        failure_code: "root_busy",
        background_processes: [bg1],
        dependents_digest: "digest-bg1",
      })
      .mockResolvedValueOnce({
        ...result,
        project_state: "retained",
        cleanup_state: "retained",
        failure_code: "root_busy",
        background_processes: [bg1, bg2],
        dependents_digest: "digest-bg1-bg2",
      })
      .mockResolvedValueOnce(result);
    await f.remove("p");
    expect(f.confirm).toHaveBeenCalledTimes(2);
    expect(f.confirm.mock.calls[0]?.[0]?.message).toContain(
      "python3 -m http.server 8000 (127.0.0.1:8000) — Chat 1",
    );
    expect(f.confirm.mock.calls[1]?.[0]?.message).toContain(
      "npm run dev (127.0.0.1:5173) — Chat 1",
    );
    expect(f.client.createProjectRemoval).toHaveBeenNthCalledWith(
      2,
      "p",
      expect.objectContaining({ force: true, dependents_digest: "digest-bg1", operation_id: "op-2" }),
    );
    expect(f.client.createProjectRemoval).toHaveBeenNthCalledWith(
      3,
      "p",
      expect.objectContaining({ force: true, dependents_digest: "digest-bg1-bg2", operation_id: "op-3" }),
    );
  });

  it("re-prompts with the updated running set after the first forced attempt and sends no further force when declined", async () => {
    const f = setup();
    const bg1 = {
      process_id: "bg_1",
      project_id: "p",
      session_id: "s1",
      session_archived: false,
      command: "python3 -m http.server 8000",
      working_dir: "/tmp/p",
      started_at: "2026-04-20T00:00:00Z",
      running: true,
      ports: ["127.0.0.1:8000"],
    };
    const bg2 = {
      ...bg1,
      process_id: "bg_2",
      command: "npm run dev",
      ports: ["127.0.0.1:5173"],
    };
    f.client.assessProjectRemoval.mockResolvedValueOnce({ ...assessment, background_processes: [bg1] });
    f.review.mockResolvedValue(["acme/one"]);
    f.confirm.mockResolvedValueOnce(true).mockResolvedValueOnce(false);
    f.client.createProjectRemoval
      .mockResolvedValueOnce({
        ...result,
        project_state: "retained",
        cleanup_state: "retained",
        failure_code: "root_busy",
        background_processes: [bg1],
        dependents_digest: "digest-bg1",
      })
      .mockResolvedValueOnce({
        ...result,
        project_state: "retained",
        cleanup_state: "retained",
        failure_code: "root_busy",
        background_processes: [bg1, bg2],
        dependents_digest: "digest-bg1-bg2",
      });

    await f.remove("p");

    expect(f.confirm).toHaveBeenCalledTimes(2);
    expect(f.confirm.mock.calls[0]?.[0]?.message).toContain("python3 -m http.server 8000");
    expect(f.confirm.mock.calls[1]?.[0]?.message).toContain("npm run dev");
    expect(f.client.createProjectRemoval).toHaveBeenCalledTimes(2);
    expect(f.client.createProjectRemoval).toHaveBeenNthCalledWith(
      2,
      "p",
      expect.objectContaining({ force: true, dependents_digest: "digest-bg1" }),
    );
  });

  it("fails closed without forcing deletion when root_busy omits dependents_digest", async () => {
    const f = setup();
    f.client.createProjectRemoval.mockResolvedValueOnce({
      ...result,
      project_state: "retained",
      cleanup_state: "retained",
      failure_code: "root_busy",
      workers: 1,
    });
    await f.remove("p");
    expect(f.confirm).not.toHaveBeenCalled();
    expect(f.client.createProjectRemoval).toHaveBeenCalledOnce();
    expect(f.notify).toHaveBeenCalledOnce();
    expect(f.retire).not.toHaveBeenCalled();
  });

  it("completes deletion after failed assessment with a stable running command and shows it on re-review", async () => {
    const f = setup();
    const bg1: ProjectBackgroundProcess = {
      process_id: "bg_1",
      project_id: "p",
      session_id: "s-1",
      session_title: "Chat 1",
      session_archived: false,
      command: "python3 -m http.server 8000",
      working_dir: ".",
      started_at: "2026-10-30T12:00:00Z",
      running: true,
      ports: ["127.0.0.1:8000"],
    };
    f.client.assessProjectRemoval.mockRejectedValueOnce(new Error("assessment failed"));
    f.client.createProjectRemoval
      .mockResolvedValueOnce({
        ...result,
        project_state: "retained",
        cleanup_state: "retained",
        failure_code: "root_busy",
        background_processes: [bg1],
        dependents_digest: "digest-bg1",
      })
      .mockResolvedValueOnce(result);
    f.review.mockResolvedValueOnce([]);
    await f.remove("p");
    expect(f.review).toHaveBeenCalledTimes(1);
    expect(f.review).toHaveBeenNthCalledWith(1, null, "p");
    expect(f.confirm).toHaveBeenCalledWith(
      expect.objectContaining({
        message: expect.stringContaining("python3 -m http.server 8000 (127.0.0.1:8000) — Chat 1"),
      }),
    );
    expect(f.client.createProjectRemoval).toHaveBeenNthCalledWith(
      2,
      "p",
      expect.objectContaining({ force: true, dependents_digest: "digest-bg1" }),
    );
    expect(f.retire).toHaveBeenCalledWith("p");
  });

  it("re-reviews updated running commands after failed assessment when the running set changes", async () => {
    const f = setup();
    const bg1: ProjectBackgroundProcess = {
      process_id: "bg_1",
      project_id: "p",
      session_id: "s-1",
      session_title: "Chat 1",
      session_archived: false,
      command: "python3 -m http.server 8000",
      working_dir: ".",
      started_at: "2026-10-30T12:00:00Z",
      running: true,
      ports: ["127.0.0.1:8000"],
    };
    const bg2: ProjectBackgroundProcess = {
      ...bg1,
      process_id: "bg_2",
      command: "npm run dev",
      ports: ["127.0.0.1:5173"],
    };
    f.client.assessProjectRemoval.mockRejectedValueOnce(new Error("assessment failed"));
    f.client.createProjectRemoval
      .mockResolvedValueOnce({
        ...result,
        project_state: "retained",
        cleanup_state: "retained",
        failure_code: "root_busy",
        background_processes: [bg1],
        dependents_digest: "digest-bg1",
      })
      .mockResolvedValueOnce({
        ...result,
        project_state: "retained",
        cleanup_state: "retained",
        failure_code: "root_busy",
        background_processes: [bg1, bg2],
        dependents_digest: "digest-bg1-bg2",
      })
      .mockResolvedValueOnce(result);
    f.review.mockResolvedValueOnce([]);
    await f.remove("p");
    expect(f.confirm).toHaveBeenCalledTimes(2);
    expect(f.confirm.mock.calls[0]?.[0]?.message).toContain("python3 -m http.server 8000");
    expect(f.confirm.mock.calls[1]?.[0]?.message).toContain("npm run dev");
    expect(f.client.createProjectRemoval).toHaveBeenNthCalledWith(
      3,
      "p",
      expect.objectContaining({ force: true, dependents_digest: "digest-bg1-bg2" }),
    );
    expect(f.retire).toHaveBeenCalledWith("p");
  });
});

it("polls an accepted operation until settlement without retiring early", async () => {
  const f = setup();
  const running: ProjectRemovalResult = { ...result, operation_id: "op-1", project_state: "unknown", progress: { phase: "chats" as const, completed: 1, total: 3 } };
  f.client.createProjectRemoval.mockResolvedValueOnce(running);
  f.client.getProjectRemoval.mockResolvedValueOnce(running).mockResolvedValueOnce(result);
  f.pause.mockImplementation(async () => { expect(f.retire).not.toHaveBeenCalled(); });
  await f.remove("p");
  expect(f.client.createProjectRemoval).toHaveBeenCalledOnce();
  expect(f.client.getProjectRemoval).toHaveBeenCalledTimes(2);
  expect(f.client.getProjectRemoval).toHaveBeenLastCalledWith("p", "op-1");
  expect(f.progress.mock.calls).toEqual([["p", running.progress], ["p", null]]);
  expect(f.retire).toHaveBeenCalledOnce();
  expect(f.notify).not.toHaveBeenCalled();
});
it("keeps the accepted operation identity when status becomes unreachable", async () => {
  const f = setup();
  f.client.createProjectRemoval.mockResolvedValueOnce({ ...result, operation_id: "op-1", project_state: "unknown", progress: { phase: "preparing", completed: 0, total: 0 } });
  f.client.getProjectRemoval.mockRejectedValueOnce(new Error("offline"));
  await f.remove("p");
  expect(f.retire).not.toHaveBeenCalled();
  expect(f.progress).toHaveBeenLastCalledWith("p", null);
  await f.remove("p");
  expect(f.client.createProjectRemoval).toHaveBeenCalledOnce();
  expect(f.client.getProjectRemoval.mock.calls).toEqual([["p", "op-1"], ["p", "op-1"]]);
  expect(f.retire).toHaveBeenCalledOnce();
  expect(f.report).toHaveBeenCalledOnce();
});
it("keeps polling an accepted operation through a transport gap", async () => {
  const f = setup();
  const running: ProjectRemovalResult = { ...result, operation_id: "op-1", project_state: "unknown", progress: { phase: "files" as const, completed: 0, total: 0 } };
  f.client.createProjectRemoval.mockResolvedValueOnce(running);
  f.client.getProjectRemoval
    .mockRejectedValueOnce(new BackendTransportError(new TypeError("Failed to fetch"), "reachable"))
    .mockResolvedValueOnce(running)
    .mockResolvedValueOnce(result);
  await f.remove("p");
  expect(f.pause.mock.calls.map(([unanswered]) => unanswered)).toEqual([0, 1, 0]);
  expect(f.client.getProjectRemoval).toHaveBeenCalledTimes(3);
  expect(f.progress.mock.calls).toEqual([["p", running.progress], ["p", null]]);
  expect(f.retire).toHaveBeenCalledOnce();
  expect(f.report).not.toHaveBeenCalled();
});
it("reports an unconfirmed outcome once status stays unanswered", async () => {
  const f = setup();
  f.client.createProjectRemoval.mockResolvedValueOnce({ ...result, project_state: "unknown", progress: { phase: "preparing" as const, completed: 0, total: 0 } });
  f.client.getProjectRemoval.mockRejectedValue(new BackendTransportError(new TypeError("Failed to fetch"), "reachable"));
  await f.remove("p");
  expect(f.client.getProjectRemoval).toHaveBeenCalledTimes(8);
  expect(f.retire).not.toHaveBeenCalled();
  expect(f.report).toHaveBeenCalledOnce();
  expect(f.progress).toHaveBeenLastCalledWith("p", null);
});

it("recovers through transport gaps before the first status response", async () => {
  const f = setup();
  const offline = new BackendTransportError(new TypeError("Failed to fetch"), "reachable");
  f.client.createProjectRemoval.mockRejectedValueOnce(offline);
  f.client.getProjectRemoval.mockRejectedValueOnce(offline).mockRejectedValueOnce(offline).mockResolvedValueOnce(result);
  await f.remove("p");
  expect(f.client.createProjectRemoval).toHaveBeenCalledOnce();
  expect(f.client.getProjectRemoval.mock.calls).toEqual([["p", "op-1"], ["p", "op-1"], ["p", "op-1"]]);
  expect(f.pause.mock.calls).toEqual([[1], [2]]);
  expect(f.retire).toHaveBeenCalledOnce();
  expect(f.report).not.toHaveBeenCalled();
});
it("bounds initial status recovery and looks for the same operation later", async () => {
  const f = setup();
  const offline = new BackendTransportError(new TypeError("Failed to fetch"), "reachable");
  f.client.createProjectRemoval.mockRejectedValueOnce(offline);
  f.client.getProjectRemoval.mockRejectedValue(offline);
  await f.remove("p");
  expect(f.client.getProjectRemoval).toHaveBeenCalledTimes(8);
  expect(f.report).toHaveBeenCalledOnce();
  expect(f.retire).not.toHaveBeenCalled();
  f.client.getProjectRemoval.mockReset().mockResolvedValue(result);
  await f.remove("p");
  expect(f.client.createProjectRemoval).toHaveBeenCalledOnce();
  expect(f.client.getProjectRemoval).toHaveBeenCalledWith("p", "op-1");
  expect(f.retire).toHaveBeenCalledOnce();
});
it("does not re-display stale assessed commands when a root_busy answer lists no commands", async () => {
  const f = setup();
  const assessedBg: ProjectBackgroundProcess = {
    process_id: "bg_stale",
    project_id: "p",
    session_id: "s-1",
    session_title: "Chat 1",
    session_archived: false,
    command: "python3 -m http.server 9999",
    working_dir: ".",
    started_at: "2026-10-30T12:00:00Z",
    running: true,
    ports: ["127.0.0.1:9999"],
  };
  f.client.assessProjectRemoval.mockResolvedValueOnce({
    ...assessment,
    background_processes: [assessedBg],
  });
  f.client.createProjectRemoval
    .mockResolvedValueOnce({
      ...result,
      project_state: "retained",
      cleanup_state: "retained",
      failure_code: "root_busy",
      workers: 1,
      dependents_digest: "digest-no-bg",
    })
    .mockResolvedValueOnce(result);
  await f.remove("p");
  expect(f.confirm).toHaveBeenCalledOnce();
  expect(f.confirm.mock.calls[0]?.[0]?.message).not.toContain("python3 -m http.server 9999");
  expect(f.confirm.mock.calls[0]?.[0]?.message).not.toContain("background command");
  expect(f.client.createProjectRemoval).toHaveBeenLastCalledWith(
    "p",
    expect.objectContaining({ force: true, dependents_digest: "digest-no-bg" }),
  );
});

it("names unsaved files and active chats with overflow summary in forced removal message", async () => {
  const f = setup();
  f.client.createProjectRemoval
    .mockResolvedValueOnce({
      ...result,
      project_state: "retained",
      cleanup_state: "retained",
      failure_code: "root_busy",
      documents: 6,
      sessions: 7,
      dependents_digest: "digest-named",
      document_paths: [
        "src/a.ts",
        "src/b.ts",
        "src/c.ts",
        "src/d.ts",
        "src/e.ts",
        "src/f.ts",
      ],
      session_titles: [
        "Chat 1",
        "Chat 2",
        "Chat 3",
        "Chat 4",
        "Chat 5",
        "Chat 6",
        "Chat 7",
      ],
    })
    .mockResolvedValueOnce(result);
  await f.remove("p");
  expect(f.confirm).toHaveBeenCalledOnce();
  const message = f.confirm.mock.calls[0]?.[0]?.message ?? "";
  expect(message).toContain("src/a.ts");
  expect(message).toContain("src/e.ts");
  expect(message).not.toContain("src/f.ts");
  expect(message).toContain("and 1 more");
  expect(message).toContain("Chat 1");
  expect(message).toContain("Chat 5");
  expect(message).not.toContain("Chat 6");
  expect(message).toContain("and 2 more");
});

it("names every worker whose changes cannot be read", async () => {
  const f = setup();
  const workers = ["Ada", "Ben", "Cleo", "Dora", "Emil", "Finn"];
  f.client.createProjectRemoval.mockResolvedValueOnce({
    ...result,
    project_state: "retained",
    cleanup_state: "retained",
    failure_code: "root_busy",
    overlays: 8,
    unreadable_workers: workers,
    dependents_digest: "digest-unreadable",
  });
  f.confirm.mockResolvedValueOnce(false);
  await f.remove("p");
  const message = f.confirm.mock.calls[0]?.[0]?.message ?? "";
  for (const worker of workers) expect(message).toContain(`• ${worker}`);
  expect(message).toContain("and 2 more");
});

it("explains wait when busy with empty dependents list and lets user cancel", async () => {
  const f = setup();
  f.client.createProjectRemoval.mockResolvedValueOnce({
    ...result,
    project_state: "retained",
    cleanup_state: "retained",
    failure_code: "root_busy",
    documents: 0,
    sessions: 0,
    workers: 0,
    overlays: 0,
    dependents_digest: "digest-empty",
  });
  f.confirm.mockResolvedValueOnce(false);
  await f.remove("p");
  expect(f.confirm).toHaveBeenCalledOnce();
  const confirmReq = f.confirm.mock.calls[0]?.[0];
  expect(confirmReq?.message).not.toContain("will be discarded or stopped");
  expect(confirmReq?.message).toContain("wait");
  expect(f.client.createProjectRemoval).toHaveBeenCalledTimes(1);
});

it("does not report the project as removed when managed files are pending on a retained project", async () => {
  const f = setup();
  f.client.createProjectRemoval.mockResolvedValueOnce({
    ...result,
    project_state: "retained",
    cleanup_state: "retained",
    managed_files_state: "pending",
    reason: "Could not remove project record.",
  });
  await f.remove("p");
  expect(f.retire).not.toHaveBeenCalled();
  expect(f.notify).toHaveBeenCalledOnce();
  const notice = f.notify.mock.calls[0]?.[0];
  expect(notice?.severity).toBe("error");
  expect(notice?.message).not.toContain("The project was removed");
  expect(notice?.message).toContain("Could not remove project record.");
});
