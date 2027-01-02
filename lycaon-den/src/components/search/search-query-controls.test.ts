import { createRoot, flush } from "solid-js";
import { describe, expect, it } from "vitest";
import { armReplace } from "../../search/replace-arm.ts";
import { createSearchQueryControls } from "./search-query-controls.ts";

function setupArmedRename(seed = "oldName kind:code project:current") {
  armReplace({
    originProjectId: "proj-1",
    query: "oldName",
    replacement: "newName",
    wholeWord: true,
    caseSensitive: true,
    regex: false,
    renameFrom: "oldName",
  });
  let dispose!: () => void;
  let controls!: ReturnType<typeof createSearchQueryControls>;
  createRoot((cleanup) => {
    dispose = cleanup;
    controls = createSearchQueryControls({
      seed: () => seed,
      seedSerial: () => 1,
      originProjectId: () => "proj-1",
      replaceModeRequested: () => true,
    });
  });
  return { controls, dispose };
}

describe("createSearchQueryControls rename mode", () => {
  it("clears renameFrom when the search text diverges from the armed symbol", () => {
    const { controls, dispose } = setupArmedRename();
    try {
      expect(controls.renameFrom()).toBe("oldName");
      controls.setQuery("somethingElse kind:code project:current");
      flush();
      expect(controls.renameFrom()).toBeNull();
    } finally {
      dispose();
    }
  });

  it("clears renameFrom when wholeWord, caseSensitive, or regex diverges from strict rename options", () => {
    for (const patch of [
      { wholeWord: false },
      { caseSensitive: false },
      { regex: true },
    ]) {
      const { controls, dispose } = setupArmedRename();
      try {
        expect(controls.renameFrom()).toBe("oldName");
        controls.patchMatchPrefs(patch);
        flush();
        expect(controls.renameFrom()).toBeNull();
      } finally {
        dispose();
      }
    }
  });

  it("clears renameFrom when replace mode is turned off", () => {
    const { controls, dispose } = setupArmedRename();
    try {
      expect(controls.renameFrom()).toBe("oldName");
      controls.setReplaceMode(false);
      flush();
      expect(controls.renameFrom()).toBeNull();
    } finally {
      dispose();
    }
  });
});
