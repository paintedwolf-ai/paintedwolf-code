import { afterEach, describe, expect, it } from "vitest";
import { contributionCommandAvailable, nativeCommandId } from "./dispatch.ts";
import { seedStockFrame } from "./stock-frame-test.ts";
import { resetContributionStoreForTest } from "./contribution-store.ts";

afterEach(resetContributionStoreForTest);

describe("restore these lines", () => {
  it.each([true, false])("is offered only where the caret is in a change: %s", (filesLinesRestorable) => {
    seedStockFrame({ filesStageActive: true, filesLinesRestorable });
    expect(contributionCommandAvailable(nativeCommandId("files.rejectHunk")!)).toBe(filesLinesRestorable);
  });
});
