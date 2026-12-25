import { describe, expect, it } from "vitest";
import { noteHostInfo } from "../../platform/connection/host-identity.ts";
import { testHostInfo } from "../../platform/connection/host-identity-test.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { PendingRequests, requestKey, type RequestProgress } from "./pending-requests.ts";

const states: Record<RequestProgress["state"], { open: boolean; waits: boolean }> = {
  reviewing: { open: false, waits: true },
  reviewed: { open: false, waits: false },
  exporting: { open: false, waits: true },
  committing: { open: true, waits: true },
  unconfirmed: { open: true, waits: false },
  checking: { open: true, waits: true },
  ended: { open: false, waits: false },
};
const sender = {};
const at = (state: RequestProgress["state"]) => ({ state, message: "", sender, work: "file" });

describe.each(Object.entries(states))("a request that is %s", (name, { open, waits }) => {
  const state = name as RequestProgress["state"];

  it("gives way to a new one only when nothing is open", () => {
    const requests = new PendingRequests<string>();
    const first = requests.start("key", at(state));
    expect(requests.start("key", at("reviewing")) === undefined).toBe(open);
    expect(requests.at("key") === first).toBe(open);
  });

  it("waits for its own client only", () => {
    const request = new PendingRequests<string>().start("key", at(state));
    expect(request?.waitsFor(sender)).toBe(waits);
    expect(request?.waitsFor({})).toBe(false);
  });

  it("cannot be removed while open", () => {
    const requests = new PendingRequests<string>();
    const first = requests.start("key", at(state));
    first?.remove();
    expect(requests.at("key") === first).toBe(open);
  });

  it("leaves the request that took its place alone", () => {
    const requests = new PendingRequests<string>();
    const first = requests.start("key", at(state));
    if (open) first?.update({ state: "ended", message: "done" });
    first?.remove();
    const second = requests.start("key", at("unconfirmed"));
    first?.update({ state: "ended", message: "first" });
    first?.remove();
    expect(requests.at("key")).toBe(second);
    expect(second?.value).toEqual(at("unconfirmed"));
  });

  it("cannot follow the end of the same request", () => {
    const request = new PendingRequests<string>().start("key", at("committing"));
    request?.update({ state: "ended", message: "saved" });
    request?.update({ state, message: "late", generation: 4 });
    expect(request?.value).toEqual({ ...at("ended"), message: "saved", work: undefined });
  });

  it("holds what it works on until it ends", () => {
    const request = new PendingRequests<string>().start("key", at("reviewing"));
    request?.update({ state });
    expect(request?.value.work).toBe(state === "ended" ? undefined : "file");
  });

  it("is let go once it was seen only if it ended", () => {
    const requests = new PendingRequests<string>();
    requests.start("key", at(state));
    requests.forgetEnded("key");
    expect(requests.at("key") === undefined).toBe(state === "ended");
  });
});

it("names a database the same for every client of one person on one host, and for nobody else", () => {
  const client = (info?: ReturnType<typeof testHostInfo>) => {
    const made = stubClient();
    if (info) noteHostInfo(info, made);
    return made;
  };
  const key = (made: ReturnType<typeof client>, chat = "chat") => requestKey(made, "project", chat, "root");
  const here = key(client(testHostInfo()));
  expect(here).toBeDefined();
  expect(key(client(testHostInfo({ boot_id: "restarted" })))).toBe(here);
  expect(key(client(testHostInfo({ host_id: crypto.randomUUID() })))).not.toBe(here);
  expect(key(client(testHostInfo({ caller: { ...testHostInfo().caller, id: crypto.randomUUID() } })))).not.toBe(here);
  expect(key(client(testHostInfo()), "other")).not.toBe(here);
  // The identity of the last host says nothing about a client that has not been answered.
  expect(key(client())).toBeUndefined();
});
