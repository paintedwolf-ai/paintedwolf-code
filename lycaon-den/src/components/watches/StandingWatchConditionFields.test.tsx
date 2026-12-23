// @vitest-environment jsdom
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { expect, it } from "vitest";
import type { ConditionDraft } from "../../watches/watch-conditions.ts";
import { StandingWatchConditionFields } from "./StandingWatchConditionFields.tsx";

it("bounds alternatives and keeps focus and edits tied to surviving condition identities", async () => {
  const [rows, setRows] = createSignal<ConditionDraft[]>([
    { id: 2, kind: "timer", calendar: { days: ["monday"], times: "09:00" } },
  ]);
  render(() => (
    <StandingWatchConditionFields
      fields={{ id: key => key, describedBy: () => undefined, retry: () => undefined, folders: [] }}
      zone="UTC" conditions={rows()} onChange={setRows}
    />
  ));
  const add = screen.getByTestId<HTMLButtonElement>("standing-watch-add-condition");
  const kind = (index: number) => screen.getByLabelText("Condition " + index + " kind");
  const remove = (index: number) => {
    fireEvent.click(screen.getByRole("button", { name: "Remove Condition " + index }));
    flush();
  };
  const addAlternative = () => {
    fireEvent.click(add);
    flush();
  };

  expect(screen.queryByRole("button", { name: /Remove Condition/ })).toBeNull();
  for (let index = 2; index <= 8; index++) {
    addAlternative();
    await Promise.resolve();
    expect(document.activeElement).toBe(kind(index));
    const input = screen.getByLabelText("Condition " + index + " interval minutes");
    input.focus();
    fireEvent.input(input, { target: { value: String(index * 15) } });
    flush();
    expect(document.activeElement).toBe(input);
  }
  expect(add.disabled).toBe(true);
  addAlternative();
  expect(rows()).toHaveLength(8);

  const original = rows();
  const neighbor = kind(5);
  remove(4);
  await Promise.resolve();
  expect(document.activeElement).toBe(neighbor);
  expect(kind(4)).toBe(neighbor);
  expect(rows()).toEqual(original.filter((_, index) => index !== 3));
  expect(screen.getByLabelText<HTMLInputElement>("Condition 4 interval minutes").value).toBe("75");

  addAlternative();
  expect(rows().at(-1)?.every_minutes).toBe("");
  expect(new Set(rows().map(row => row.id)).size).toBe(8);
  for (let index = 8; index >= 2; index--) {
    remove(index);
    await Promise.resolve();
    expect(document.activeElement).toBe(kind(index - 1));
  }
  expect(screen.queryByRole("button", { name: /Remove Condition/ })).toBeNull();
  fireEvent.click(screen.getByLabelText("Friday"));
  flush();
  expect(rows()).toEqual([{ id: 2, kind: "timer", calendar: { days: ["monday", "friday"], times: "09:00" } }]);
});
