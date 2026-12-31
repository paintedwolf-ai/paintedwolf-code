import { createSignal, flush } from "solid-js";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { describe, expect, it, vi } from "vitest";
import { DenNumberInput } from "./DenNumberInput.tsx";

describe("DenNumberInput", () => {
  it("uses one native numeric field without redundant stepper buttons", () => {
    const onInput = vi.fn();
    render(() => (
      <DenNumberInput
        aria-label="Retries"
        value="2"
        min="0"
        max="5"
        onInput={onInput}
      />
    ));

    const input = screen.getByRole("spinbutton", {
      name: "Retries",
    }) as HTMLInputElement;
    expect(input.value).toBe("2");
    expect(input.min).toBe("0");
    expect(input.max).toBe("5");
    expect(screen.queryByRole("button")).toBeNull();
    expect(onInput).not.toHaveBeenCalled();
  });

  it("reports a number, null once emptied, and nothing for text that is not a number yet", () => {
    const onNumber = vi.fn();
    const onInput = vi.fn();
    render(() => <DenNumberInput aria-label="Ceiling" step="0.01" onInput={onInput} onNumber={onNumber} />);
    const input = screen.getByRole("spinbutton", { name: "Ceiling" }) as HTMLInputElement;
    fireEvent.input(input, { target: { value: "12.5" } });
    fireEvent.input(input, { target: { value: "" } });
    Object.defineProperty(input, "validity", { configurable: true, value: { badInput: true } });
    fireEvent.input(input, { target: { value: "" } });
    expect(onNumber.mock.calls).toEqual([[12.5], [null]]);
    expect(onInput).toHaveBeenCalledTimes(3);
  });

  it("preserves focused decimal drafts across reactive updates and reconciles on blur", () => {
    const [value, setValue] = createSignal(5);
    const onBlur = vi.fn();
    render(() => (
      <DenNumberInput
        aria-label="Spend ceiling"
        step="0.01"
        value={value()}
        onNumber={(next) => { if (next !== null) setValue(next); }}
        onBlur={onBlur}
      />
    ));
    const input = screen.getByRole("spinbutton", { name: "Spend ceiling" }) as HTMLInputElement;
    input.focus();
    fireEvent.input(input, { target: { value: "" } });
    flush();
    expect(input.value).toBe("");
    fireEvent.input(input, { target: { value: "12" } });
    flush();
    expect(value()).toBe(12);
    expect(input.value).toBe("12");
    // Simulate focused incomplete decimal ("12.") while prop updates to a divergent value (99).
    Object.defineProperty(input, "validity", { configurable: true, value: { badInput: true } });
    setValue(99);
    flush();
    expect(input.value).toBe("12");
    Object.defineProperty(input, "validity", { configurable: true, value: { badInput: false } });
    // Blur reconciles the divergent focused draft to the latest reactive value (99).
    fireEvent.blur(input);
    flush();
    expect(onBlur).toHaveBeenCalledOnce();
    expect(input.value).toBe("99");

    // Re-focus, type a valid decimal, and blur cleanly.
    input.focus();
    fireEvent.input(input, { target: { value: "12.5" } });
    flush();
    expect(value()).toBe(12.5);
    fireEvent.blur(input);
    expect(onBlur).toHaveBeenCalledTimes(2);
    expect(input.value).toBe("12.5");
  });
});
