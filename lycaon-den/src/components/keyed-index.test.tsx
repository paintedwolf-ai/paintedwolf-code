import { cleanup, render } from "@solidjs/testing-library";
import { createSignal, flush, onCleanup, onSettled, untrack } from "solid-js";
import { afterEach, describe, expect, it } from "vitest";
import { KeyedIndex } from "./keyed-index.tsx";

type Row = { key: string; label: string };

function labels(container: HTMLElement): string[] {
  return [...container.querySelectorAll('[data-testid="row"]')].map((row) => row.textContent ?? "");
}

afterEach(cleanup);

describe("KeyedIndex", () => {
  it("updates a row in place when content changes under a stable key", () => {
    const [rows, setRows] = createSignal<Row[]>([{ key: "a", label: "one" }]);
    let mounts = 0;
    const { container } = render(() => (
      <KeyedIndex each={rows()} keyOf={(row) => row.key}>
        {(row) => {
          onSettled(() => { mounts++; });
          return <span data-testid="row">{row().label}</span>;
        }}
      </KeyedIndex>
    ));

    expect(labels(container)).toEqual(["one"]);
    setRows([{ key: "a", label: "two" }]);
    flush();
    expect(mounts).toBe(1);
    expect(labels(container)).toEqual(["two"]);
  });

  it("mounts a fresh row for a new key", () => {
    // A mount-time branch must not see a different item.
    const [rows, setRows] = createSignal<Row[]>([{ key: "a", label: "alpha" }]);
    let mounts = 0;
    const { container } = render(() => (
      <KeyedIndex each={rows()} keyOf={(row) => row.key}>
        {(row) => {
          onSettled(() => { mounts++; });
          const mountedKey = untrack(row).key;
          return (
            <span data-testid="row" data-mounted-key={mountedKey}>
              {row().label}
            </span>
          );
        }}
      </KeyedIndex>
    ));

    setRows([{ key: "b", label: "beta" }]);
    flush();
    const row = container.querySelector('[data-testid="row"]');
    expect(mounts).toBe(2);
    expect(row?.getAttribute("data-mounted-key")).toBe("b");
    expect(row?.textContent).toBe("beta");
  });

  it("keeps a row mounted when its key moves, and moves its index with it", () => {
    // A sliding window: the list gains a row ahead and loses one behind.
    const [rows, setRows] = createSignal<Row[]>([
      { key: "a", label: "a" }, { key: "b", label: "b" }, { key: "c", label: "c" },
    ]);
    const mounted: string[] = [];
    const unmounted: string[] = [];
    const { container } = render(() => (
      <KeyedIndex each={rows()} keyOf={(row) => row.key}>
        {(row, index) => {
          const key = untrack(row).key;
          onSettled(() => { mounted.push(key); });
          onCleanup(() => { unmounted.push(untrack(row).key); });
          return <span data-testid="row">{`${row().label}@${index()}`}</span>;
        }}
      </KeyedIndex>
    ));

    setRows([{ key: "b", label: "b" }, { key: "c", label: "c" }, { key: "d", label: "d" }]);
    flush();

    expect(mounted).toEqual(["a", "b", "c", "d"]);
    expect(unmounted).toEqual(["a"]);
    expect(labels(container)).toEqual(["b@0", "c@1", "d@2"]);
  });

  it("follows a reorder without remounting", () => {
    const [rows, setRows] = createSignal<Row[]>([{ key: "a", label: "a" }, { key: "b", label: "b" }]);
    let mounts = 0;
    const { container } = render(() => (
      <KeyedIndex each={rows()} keyOf={(row) => row.key}>
        {(row) => {
          onSettled(() => { mounts++; });
          return <span data-testid="row">{row().label}</span>;
        }}
      </KeyedIndex>
    ));

    setRows([{ key: "b", label: "b" }, { key: "a", label: "a" }]);
    flush();

    expect(mounts).toBe(2);
    expect(labels(container)).toEqual(["b", "a"]);
  });

  it("restores the empty fallback after disposing the rows", () => {
    const [rows, setRows] = createSignal<Row[]>([]);
    const { container } = render(() => (
      <KeyedIndex each={rows()} keyOf={(row) => row.key} fallback={<span>No rows</span>}>
        {(row) => <span data-testid="row">{row().label}</span>}
      </KeyedIndex>
    ));
    expect(container.textContent).toBe("No rows");

    setRows([{ key: "a", label: "alpha" }]);
    flush();
    expect(labels(container)).toEqual(["alpha"]);
    expect(container.textContent).toBe("alpha");

    setRows([]);
    flush();
    expect(labels(container)).toEqual([]);
    expect(container.textContent).toBe("No rows");
  });

  it("renders every item when two share a key", () => {
    const rows: Row[] = [{ key: "a", label: "first" }, { key: "a", label: "second" }];
    const { container } = render(() => (
      <KeyedIndex each={rows} keyOf={(row) => row.key}>
        {(row) => <span data-testid="row">{row().label}</span>}
      </KeyedIndex>
    ));
    expect(labels(container)).toEqual(["first", "second"]);
  });
});
