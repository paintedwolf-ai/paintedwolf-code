// @vitest-environment jsdom
import { readFileSync } from "node:fs";
import { runInNewContext } from "node:vm";
import { afterEach, expect, it } from "vitest";

afterEach(() => document.body.replaceChildren());

it("the embedded driver preserves observed control identity and checked state", () => {
  document.body.innerHTML = '<input id="task" value="private"><input id="done" type="checkbox">';
  document.querySelectorAll("input").forEach((input) => {
    Object.defineProperty(input, "offsetParent", { get: () => document.body });
  });
  const bundle = readFileSync("../lycaon/internal/browser/embed/semantic_driver.js", "utf8");
  runInNewContext(bundle, window, { filename: "semantic_driver.js" });
  const state = window.__lycaonDriver?.state();
  expect(state).toMatchObject({ interactive: [
    { id: "task", type: "text" },
    { id: "done", type: "checkbox", checked: false },
  ] });
  expect(JSON.stringify(state)).not.toContain("private");
  const snap = window.__lycaonDriver?.snapshot();
  expect(snap).toHaveProperty("viewport");
});

it("the embedded driver tracks XHR on send and selects options by identity while refusing disabled options", async () => {
  delete window.__lycaonDriver;
  delete window.__lycaonPending;
  delete window.__lycaonMutations;
  document.body.innerHTML = `
    <select data-testid="embed-select">
      <option value="dup">First</option>
      <option value="dup">Second</option>
      <optgroup label="Disabled" disabled>
        <option value="blocked">Blocked</option>
      </optgroup>
    </select>
  `;
  const select = document.querySelector("select")!;
  Object.defineProperty(select, "offsetParent", { get: () => document.body });

  const bundle = readFileSync("../lycaon/internal/browser/embed/semantic_driver.js", "utf8");
  runInNewContext(bundle, window, { filename: "semantic_driver.js" });
  const driver = window.__lycaonDriver!;

  const xhr = new window.XMLHttpRequest();
  xhr.open("GET", "/unsent-embed");
  expect(window.__lycaonPending).toBe(0);

  const picked = await driver.select({ testid: "embed-select", value: "Second" });
  expect(picked.ok).toBe(true);
  expect(select.selectedIndex).toBe(1);
  expect(select.selectedOptions[0]).toBe(select.options[1]);

  const refused = await driver.select({ testid: "embed-select", value: "blocked" });
  expect(refused.ok).toBe(false);
  expect(refused.error).toBe("option not enabled");
  expect(select.selectedIndex).toBe(1);
});
