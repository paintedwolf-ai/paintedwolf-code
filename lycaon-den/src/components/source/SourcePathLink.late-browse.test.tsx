import { cleanup, fireEvent, render, screen } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import type { SourceDirListing } from "../../api/types.ts";
import {
  registerOpenSourceProjectLookup,
  registerOpenSourceSink,
  resetOpenSourceForTests,
  type SourceNavigationRequest,
} from "../../platform/navigation/open-source.ts";
import { NoticeReporterProvider } from "../../notices/notice-reporter.tsx";
import { SourcePathLink } from "./SourcePathLink.tsx";

let mockedClient: Partial<LycaonClient> | null = null;
vi.mock("../../platform/connection/app-connection.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../platform/connection/app-connection.ts")>()),
  getLycaonClient: () => mockedClient as LycaonClient | null,
}));

const ROOTS = [
  { id: "r1", path: "/repo-a", is_primary: true },
  { id: "r2", path: "/repo-b", is_primary: false },
];

type Deferred<T> = {
  promise: Promise<T>;
  resolve: (value: T) => void;
  reject: (error: unknown) => void;
};

function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  let reject!: (error: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function listing(rootId: string, names: string[]): SourceDirListing {
  return {
    workspace_id: "ws-1",
    root_id: rootId,
    dir: ".",
    watch_complete: true,
    entries: names.map((name) => ({ name, is_dir: false, size: 12 })),
  };
}

function makeBrowseClient(
  r1: Promise<SourceDirListing>,
  r2: Promise<SourceDirListing>,
): Partial<LycaonClient> {
  return {
    browseProjectSource: vi.fn((_pid, target) => {
      const rootId = typeof target === "string" ? undefined : target?.rootId;
      return rootId === "r1" ? r1 : r2;
    }),
  };
}

beforeEach(() => {
  resetOpenSourceForTests();
  registerOpenSourceProjectLookup((pid) =>
    pid === "p1" ? { roots: ROOTS } : undefined,
  );
});

afterEach(() => {
  cleanup();
  resetOpenSourceForTests();
  mockedClient = null;
});

describe("SourcePathLink legacy browse navigation ownership", () => {
  it("suppresses late unique legacy browse after a newer navigation", async () => {
    const r1Browse = deferred<SourceDirListing>();
    const r2Browse = deferred<SourceDirListing>();
    mockedClient = makeBrowseClient(r1Browse.promise, r2Browse.promise);
    const opened: SourceNavigationRequest[] = [];
    registerOpenSourceSink((req) => opened.push(req));

    render(() => (
      <div>
        <SourcePathLink projectId="p1" path="shared.ts" rootRefs={ROOTS} legacyActivity />
        <SourcePathLink projectId="p1" rootId="r2" path="newer.ts" rootRefs={ROOTS} />
      </div>
    ));

    const [legacyLink, newerLink] = screen.getAllByTestId("source-path-link");
    fireEvent.click(legacyLink!);
    fireEvent.click(newerLink!);
    await Promise.resolve();
    expect(opened).toHaveLength(1);
    expect(opened[0]).toMatchObject({ rootId: "r2", path: "newer.ts" });

    r1Browse.resolve(listing("r1", ["shared.ts"]));
    r2Browse.resolve(listing("r2", []));
    await new Promise((r) => setTimeout(r, 0));
    flush();

    expect(opened).toHaveLength(1);
    expect(opened[0]).toMatchObject({ rootId: "r2", path: "newer.ts" });
  });

  it("suppresses late ambiguous chooser and late error notice after a newer navigation", async () => {
    const r1Browse = deferred<SourceDirListing>();
    const r2Browse = deferred<SourceDirListing>();
    mockedClient = makeBrowseClient(r1Browse.promise, r2Browse.promise);
    const opened: SourceNavigationRequest[] = [];
    registerOpenSourceSink((req) => opened.push(req));
    const publish = vi.fn();
    const reportError = vi.fn();

    render(() => (
      <NoticeReporterProvider reporter={{ publish, reportError }}>
        <div>
          <SourcePathLink projectId="p1" path="shared.ts" rootRefs={ROOTS} legacyActivity />
          <SourcePathLink projectId="p1" rootId="r2" path="newer.ts" rootRefs={ROOTS} />
        </div>
      </NoticeReporterProvider>
    ));

    const [legacyLink, newerLink] = screen.getAllByTestId("source-path-link");
    fireEvent.click(legacyLink!);
    fireEvent.click(newerLink!);
    await Promise.resolve();
    expect(opened).toHaveLength(1);

    r1Browse.resolve(listing("r1", ["shared.ts"]));
    r2Browse.resolve(listing("r2", ["shared.ts"]));
    await new Promise((r) => setTimeout(r, 0));
    flush();
    expect(screen.queryByRole("dialog")).toBeNull();

    const fail1 = deferred<SourceDirListing>();
    const fail2 = deferred<SourceDirListing>();
    mockedClient = makeBrowseClient(fail1.promise, fail2.promise);
    fireEvent.click(legacyLink!);
    fireEvent.click(newerLink!);
    await Promise.resolve();
    fail1.reject(new Error("late failure"));
    fail2.reject(new Error("late failure"));
    await new Promise((r) => setTimeout(r, 0));
    flush();
    expect(publish).not.toHaveBeenCalled();
    expect(reportError).not.toHaveBeenCalled();
  });

  it("opens a lone delayed legacy lookup when no newer navigation supersedes it", async () => {
    const r1Browse = deferred<SourceDirListing>();
    const r2Browse = deferred<SourceDirListing>();
    mockedClient = makeBrowseClient(r1Browse.promise, r2Browse.promise);
    const opened: SourceNavigationRequest[] = [];
    registerOpenSourceSink((req) => opened.push(req));

    render(() => (
      <SourcePathLink projectId="p1" path="shared.ts" rootRefs={ROOTS} legacyActivity />
    ));

    fireEvent.click(screen.getByTestId("source-path-link"));
    r1Browse.resolve(listing("r1", ["shared.ts"]));
    r2Browse.resolve(listing("r2", []));
    await new Promise((r) => setTimeout(r, 0));
    flush();

    expect(opened).toHaveLength(1);
    expect(opened[0]).toMatchObject({ rootId: "r1", path: "shared.ts" });
  });
});
