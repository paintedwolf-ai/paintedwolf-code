import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, describe, expect, it } from "vitest";
import {
  createVocabProgramAnalysis,
  denSrcRoot,
  discoverGeneratedUnionTypes,
} from "./vocab-type-discovery.ts";
import {
  findVocabExhaustivenessViolations,
  findVocabLiteralViolations,
} from "./vocab-type-invariants.ts";
import { VITEST_REPOSITORY_SCAN_TIMEOUT_MS } from "./vitest-timeouts.ts";

const fixtureRoots: string[] = [];

afterEach(() => {
  for (const root of fixtureRoots.splice(0)) {
    rmSync(root, { recursive: true, force: true });
  }
});

function createFixture(files: Record<string, string>): string {
  const root = mkdtempSync(join(tmpdir(), "den-vocab-type-"));
  fixtureRoots.push(root);
  const allFiles: Record<string, string> = {
    "api/types.ts": `
export interface components {
  schemas: {
    ApprovalPathAccess: "read" | "write";
    TaskScopeMode: "read" | "write";
    TaskSpec: {
      access: components["schemas"]["ApprovalPathAccess"];
      mode: components["schemas"]["TaskScopeMode"];
    };
  };
}
export type ApprovalPathAccess = components["schemas"]["ApprovalPathAccess"];
export type TaskScopeMode = components["schemas"]["TaskScopeMode"];
export type TaskSpec = components["schemas"]["TaskSpec"];
export type MessageKind = "draft" | "agent_note";
export type WorkerStatus = "pending" | "running" | "complete";
export type SingleValue = "only";
export type Message = { kind?: MessageKind; status: WorkerStatus };
`,
    "api/message-kinds.generated.ts": `
import type { MessageKind, WorkerStatus } from "./types.ts";
export const MESSAGE_KIND_DRAFT = "draft" as const satisfies MessageKind;
export const MESSAGE_KIND_NOTE = "agent_note" as const satisfies MessageKind;
export const WORKER_STATUS_PENDING = "pending" as const satisfies WorkerStatus;
export const WORKER_STATUS_RUNNING = "running" as const satisfies WorkerStatus;
export const WORKER_STATUS_COMPLETE = "complete" as const satisfies WorkerStatus;
export function isGeneratedDraft(kind: MessageKind): boolean {
  return kind === "draft";
}
`,
    ...files,
  };
  for (const [rel, body] of Object.entries(allFiles)) {
    const abs = join(root, rel);
    mkdirSync(join(abs, ".."), { recursive: true });
    writeFileSync(abs, body);
  }
  return root;
}

describe(
  "vocab-type structural invariants",
  { timeout: VITEST_REPOSITORY_SCAN_TIMEOUT_MS },
  () => {
    it("discovers generated string union types and ignores single-literal aliases", () => {
      const root = createFixture({
        "consumer/clean.ts": `
import type { MessageKind, WorkerStatus } from "../api/types.ts";
import {
  MESSAGE_KIND_DRAFT,
  WORKER_STATUS_COMPLETE,
  WORKER_STATUS_PENDING,
  WORKER_STATUS_RUNNING,
} from "../api/message-kinds.generated.ts";

export function isDraft(kind: MessageKind | undefined): boolean {
  return kind === MESSAGE_KIND_DRAFT;
}

export function label(status: WorkerStatus): string {
  switch (status) {
    case WORKER_STATUS_PENDING:
      return "Pending";
    case WORKER_STATUS_RUNNING:
      return "Running";
    case WORKER_STATUS_COMPLETE:
      return "Complete";
  }
}
`,
      });
      const analysis = createVocabProgramAnalysis(root);
      expect(analysis.registry.byName.has("MessageKind")).toBe(true);
      expect(analysis.registry.byName.has("WorkerStatus")).toBe(true);
      expect(analysis.registry.byName.has("SingleValue")).toBe(false);
      expect(findVocabLiteralViolations(analysis)).toEqual([]);
      expect(findVocabExhaustivenessViolations(analysis)).toEqual([]);
    });

    it("reports string literals compared with or switched on generated unions", () => {
      const root = createFixture({
        "consumer/literals.ts": `
import type { Message, MessageKind } from "../api/types.ts";

export function compareRight(kind: MessageKind): boolean {
  return kind === "draft";
}

export function compareLeft(msg: Message): boolean {
  return "agent_note" !== msg.kind;
}

export function switchLit(kind: MessageKind): number {
  switch (kind) {
    case "draft":
      return 1;
    case "agent_note":
      return 2;
  }
}
`,
      });
      const analysis = createVocabProgramAnalysis(root);
      const violations = findVocabLiteralViolations(analysis);
      expect(violations).toHaveLength(4);
      expect(violations.map((v) => v.message)).toEqual([
        'string literal "draft" compared with generated union MessageKind',
        'string literal "agent_note" compared with generated union MessageKind',
        'string literal "draft" in switch case on generated union MessageKind',
        'string literal "agent_note" in switch case on generated union MessageKind',
      ]);
    });

    it("reports non-exhaustive switches, silent defaults, and ?? / || vocab fallbacks", () => {
      const root = createFixture({
        "consumer/defaults.ts": `
import type { WorkerStatus } from "../api/types.ts";
import {
  WORKER_STATUS_PENDING,
  WORKER_STATUS_RUNNING,
  WORKER_STATUS_COMPLETE,
} from "../api/message-kinds.generated.ts";

export function noDefault(status: WorkerStatus): string {
  switch (status) {
    case WORKER_STATUS_PENDING:
      return "p";
  }
  return "";
}

export function silentDefault(status: WorkerStatus): string {
  switch (status) {
    case WORKER_STATUS_PENDING:
      return "p";
    default:
      return "other";
  }
}

export function defaultReturnsMember(status: WorkerStatus): WorkerStatus {
  switch (status) {
    case WORKER_STATUS_PENDING:
      return WORKER_STATUS_PENDING;
    case WORKER_STATUS_RUNNING:
      return WORKER_STATUS_RUNNING;
    case WORKER_STATUS_COMPLETE:
      return WORKER_STATUS_COMPLETE;
    default:
      return WORKER_STATUS_PENDING;
  }
}

export function defaultAssignsMember(status: WorkerStatus): WorkerStatus {
  let out: WorkerStatus = WORKER_STATUS_COMPLETE;
  switch (status) {
    case WORKER_STATUS_PENDING:
      out = WORKER_STATUS_PENDING;
      break;
    default:
      out = WORKER_STATUS_RUNNING;
      break;
  }
  return out;
}

export function nullishFallback(status: WorkerStatus | undefined): WorkerStatus {
  return status ?? WORKER_STATUS_PENDING;
}

export function orFallback(status: WorkerStatus | undefined): WorkerStatus {
  return status || WORKER_STATUS_RUNNING;
}
`,
      });
      const analysis = createVocabProgramAnalysis(root);
      const violations = findVocabExhaustivenessViolations(analysis);
      expect(violations).toHaveLength(6);
      expect(violations.map((v) => v.message)).toEqual([
        "switch on WorkerStatus omits 2 member(s) (complete, running) without a fail-closed default",
        "switch on WorkerStatus omits 2 member(s) (complete, running) and default does not reject on every reachable path",
        'switch default on WorkerStatus silently defaults to vocab member "pending"',
        'switch default on WorkerStatus silently defaults to vocab member "running"',
        'fallback "??" on WorkerStatus silently defaults to vocab member "pending"',
        'fallback "||" on WorkerStatus silently defaults to vocab member "running"',
      ]);
    });

    it("rejects partial branches, caught throws, shadowed helpers, and non-Error classes while accepting multi-path rejection", () => {
      const root = createFixture({
        "consumer/control-flow.ts": `
import type { WorkerStatus } from "../api/types.ts";
import { WORKER_STATUS_PENDING } from "../api/message-kinds.generated.ts";

class FakeError {
  readonly label = "not an Error";
}

class DomainError extends Error {}

function assertNever(_x: unknown): void {}

function failUnreachable(x: never): never {
  throw new DomainError(String(x));
}

export function partialBranch(status: WorkerStatus, debug: boolean): string {
  switch (status) {
    case WORKER_STATUS_PENDING:
      return "p";
    default:
      if (debug) throw new Error("debug");
      break;
  }
  return "continued";
}

export function caughtThrow(status: WorkerStatus): string {
  switch (status) {
    case WORKER_STATUS_PENDING:
      return "p";
    default:
      try {
        throw new Error("caught");
      } catch {
        // swallowed
      }
      return "resumed";
  }
}

export function shadowedHelper(status: WorkerStatus): string {
  switch (status) {
    case WORKER_STATUS_PENDING:
      return "p";
    default:
      assertNever(status);
      return "continued";
  }
}

export function misleadingErrorClass(status: WorkerStatus): string | FakeError {
  switch (status) {
    case WORKER_STATUS_PENDING:
      return "p";
    default:
      return new FakeError();
  }
}

export function validMultiPath(status: WorkerStatus, strict: boolean): string | DomainError {
  switch (status) {
    case WORKER_STATUS_PENDING:
      return "p";
    default:
      if (strict) {
        return failUnreachable(status as never);
      } else {
        return new DomainError("unknown");
      }
  }
}

export function validTryCatchBothReject(status: WorkerStatus): string {
  switch (status) {
    case WORKER_STATUS_PENDING:
      return "p";
    default:
      try {
        throw new Error("first");
      } catch {
        throw new DomainError("rethrow");
      }
  }
}
`,
      });
      const analysis = createVocabProgramAnalysis(root);
      const violations = findVocabExhaustivenessViolations(analysis);
      expect(violations).toHaveLength(4);
      expect(violations.map((v) => v.message)).toEqual([
        "switch on WorkerStatus omits 2 member(s) (complete, running) and default does not reject on every reachable path",
        "switch on WorkerStatus omits 2 member(s) (complete, running) and default does not reject on every reachable path",
        "switch on WorkerStatus omits 2 member(s) (complete, running) and default does not reject on every reachable path",
        "switch on WorkerStatus omits 2 member(s) (complete, running) and default does not reject on every reachable path",
      ]);
    });

    it("allows fail-closed switch defaults with throw, Error return, or assertNever", () => {
      const root = createFixture({
        "consumer/fail-closed.ts": `
import type { WorkerStatus } from "../api/types.ts";
import { WORKER_STATUS_PENDING } from "../api/message-kinds.generated.ts";

function assertNever(x: never): never {
  throw new Error(String(x));
}

export function withThrow(status: WorkerStatus): string {
  switch (status) {
    case WORKER_STATUS_PENDING:
      return "p";
    default:
      throw new Error("unknown");
  }
}

export function withErrorReturn(status: WorkerStatus): string | Error {
  switch (status) {
    case WORKER_STATUS_PENDING:
      return "p";
    default:
      return new Error("unknown");
  }
}

export function withAssertNever(status: WorkerStatus): string {
  switch (status) {
    case WORKER_STATUS_PENDING:
      return "p";
    default:
      return assertNever(status as never);
  }
}
`,
      });
      const analysis = createVocabProgramAnalysis(root);
      expect(findVocabExhaustivenessViolations(analysis)).toEqual([]);
    });

    it("ignores local non-generated union aliases and preserves identity across narrowing", () => {
      const root = createFixture({
        "consumer/identity.ts": `
import type { WorkerStatus } from "../api/types.ts";

type LocalDirection = "pending" | "running" | "complete";

export function localAliasIsNotGenerated(dir: LocalDirection): boolean {
  return dir === "pending";
}

export function narrowedGeneratedPreservesIdentity(status: WorkerStatus): number {
  if (status === "pending") return 1;
  if (status === "running") return 2;
  if (status === "complete") return 3;
  return 0;
}
`,
      });
      const analysis = createVocabProgramAnalysis(root);
      const violations = findVocabLiteralViolations(analysis);
      expect(violations).toHaveLength(3);
      expect(violations.map((v) => v.message)).toEqual([
        'string literal "pending" compared with generated union WorkerStatus',
        'string literal "running" compared with generated union WorkerStatus',
        'string literal "complete" compared with generated union WorkerStatus',
      ]);
    });

    it("handles deep alias and initializer chains and disambiguates shared member signatures", () => {
      const root = createFixture({
        "consumer/deep-and-shared.ts": `
import type { ApprovalPathAccess, TaskScopeMode, TaskSpec, WorkerStatus } from "../api/types.ts";

type Alias1 = WorkerStatus;
type Alias2 = Alias1;
type Alias3 = Alias2;
type Alias4 = Alias3;
type Alias5 = Alias4;
type Alias6 = Alias5;

type UnrelatedLocalAccess = "read" | "write";

export function deepTypeAlias(status: Alias6): boolean {
  return status === "pending";
}

export function deepInitializerChain(status: WorkerStatus): boolean {
  const s1 = status;
  const s2 = s1;
  const s3 = s2;
  const s4 = s3;
  const s5 = s4;
  const s6 = s5;
  return s6 === "running";
}

export function unrelatedSameMemberLocal(local: UnrelatedLocalAccess): boolean {
  return local === "read";
}

export function sharedSignatureGenerated(
  access: ApprovalPathAccess,
  mode: TaskScopeMode,
  spec: TaskSpec,
): boolean {
  return access === "read" && mode === "write" && spec.access === "write" && spec.mode === "read";
}
`,
      });
      const analysis = createVocabProgramAnalysis(root);
      const violations = findVocabLiteralViolations(analysis);
      expect(violations.map((v) => v.message)).toEqual([
        'string literal "pending" compared with generated union WorkerStatus',
        'string literal "running" compared with generated union WorkerStatus',
        'string literal "read" compared with generated union ApprovalPathAccess',
        'string literal "write" compared with generated union TaskScopeMode',
        'string literal "write" compared with generated union ApprovalPathAccess',
        'string literal "read" compared with generated union TaskScopeMode',
      ]);
    });

    it("discovers real generated OpenAPI unions from Den api/types.ts", () => {
      const srcRoot = denSrcRoot();
      const analysis = createVocabProgramAnalysis(srcRoot);
      const rediscovered = discoverGeneratedUnionTypes(
        srcRoot,
        analysis.program,
        analysis.checker,
      );
      expect(rediscovered.byName.has("MessageKind")).toBe(true);
      expect(rediscovered.byName.has("WorkerStatus")).toBe(true);
      expect(rediscovered.byName.has("WorkflowRunStatus")).toBe(true);
      expect(rediscovered.unions.length).toBeGreaterThanOrEqual(20);
    });
  },
);
