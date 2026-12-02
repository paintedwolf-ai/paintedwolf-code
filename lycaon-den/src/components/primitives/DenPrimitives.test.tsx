import { describe, expect, it, vi } from "vitest";
import { createSignal, flush } from "solid-js";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { DenButton, type DenButtonVariant } from "./DenButton.tsx";
import { DenCheckbox } from "./DenCheckbox.tsx";
import { DenField } from "./DenField.tsx";
import { DenInput } from "./DenInput.tsx";
import { DenRadio } from "./DenRadio.tsx";

describe("DenButton", () => {
  it.each([
    ["primary", false, "btn-primary"],
    ["primary", true, "btn-primary-compact"],
    ["ghost", true, "btn-ghost btn-compact"],
    ["danger", false, "btn-danger"],
  ] as const)("maps %s (compact: %s) to its recipe alone", (variant, compact, recipe) => {
    render(() => <DenButton variant={variant} compact={compact} data-testid="button">Save</DenButton>);
    const button = screen.getByTestId("button");
    expect([...button.classList].filter((name) => name.startsWith("btn-")).sort()).toEqual(recipe.split(" ").sort());
    expect(button.textContent).toBe("Save");
    expect(button.getAttribute("type")).toBe("button");
    expect(button.hasAttribute("variant")).toBe(false);
    expect(button.hasAttribute("compact")).toBe(false);
  });

  it("forwards disabled, type and ARIA and merges caller class", () => {
    const onClick = vi.fn();
    render(() => (
      <DenButton variant="secondary" class="ml-auto" type="submit" aria-label="Save draft" disabled onClick={onClick}>
        Save
      </DenButton>
    ));
    const btn = screen.getByRole<HTMLButtonElement>("button", { name: "Save draft" });
    expect(btn.disabled).toBe(true);
    expect(btn.type).toBe("submit");
    expect(btn.className).toContain("btn-secondary");
    expect(btn.className).toContain("ml-auto");
    btn.click();
    expect(onClick).not.toHaveBeenCalled();
  });

  it("updates class, ARIA and the forwarded listener on the same button", () => {
    const [variant, setVariant] = createSignal<DenButtonVariant>("primary");
    const primary = vi.fn();
    const ghost = vi.fn();
    render(() => (
      <DenButton
        variant={variant()}
        compact
        classList={{ "btn-flag": variant() === "primary" }}
        aria-pressed={variant() === "primary"}
        onClick={variant() === "primary" ? primary : ghost}
        data-testid="seg"
      >
        Standard
      </DenButton>
    ));
    const btn = screen.getByTestId("seg");
    expect(btn.className).toContain("btn-primary-compact");
    expect(btn.classList.contains("btn-flag")).toBe(true);
    expect(btn.getAttribute("aria-pressed")).toBe("true");
    btn.click();
    expect(primary).toHaveBeenCalledOnce();

    setVariant("ghost");
    flush();
    expect(screen.getByTestId("seg")).toBe(btn);
    expect(btn.className).toContain("btn-ghost");
    expect(btn.className).toContain("btn-compact");
    expect(btn.className).not.toContain("btn-primary-compact");
    expect(btn.classList.contains("btn-flag")).toBe(false);
    expect(btn.getAttribute("aria-pressed")).toBe("false");
    btn.click();
    expect(primary).toHaveBeenCalledOnce();
    expect(ghost).toHaveBeenCalledOnce();
  });
});

describe("DenField", () => {
  it("keeps the label associated and forwards input values, events and ARIA", () => {
    const [invalid, setInvalid] = createSignal(true);
    const [value, setValue] = createSignal("https://example.test");
    const onInput = vi.fn(setValue);
    render(() => (
      <DenField
        for="url-input"
        label="URL"
        hint="Local server"
        error="Enter a URL."
        data-testid="field"
      >
        <DenInput
          id="url-input"
          type="url"
          required
          value={value()}
          aria-invalid={invalid()}
          onInput={(event) => onInput(event.currentTarget.value)}
          data-testid="url"
        />
      </DenField>
    ));
    const field = screen.getByTestId("field") as HTMLLabelElement;
    const url = screen.getByLabelText<HTMLInputElement>(/URL/);
    expect(field.htmlFor).toBe("url-input");
    expect(field.control).toBe(url);
    expect(field.textContent).toContain("Enter a URL.");
    expect(field.textContent).not.toContain("Local server");
    expect(url.type).toBe("url");
    expect(url.required).toBe(true);
    expect(url.value).toBe("https://example.test");
    expect(url.getAttribute("aria-invalid")).toBe("true");

    fireEvent.input(url, { target: { value: "https://server.test" } });
    expect(onInput).toHaveBeenCalledWith("https://server.test");
    setInvalid(false);
    flush();
    expect(url.getAttribute("aria-invalid")).toBe("false");
    expect(url.value).toBe("https://server.test");
  });
});

describe("DenCheckbox", () => {
  it("forwards reactive native input and accessibility props", () => {
    const [checked, setChecked] = createSignal(false);
    const [disabled, setDisabled] = createSignal(false);
    render(() => (
      <DenCheckbox class="row" controlClass="control" aria-invalid={checked()}
        checked={checked()} disabled={disabled()}
        onChange={(event) => setChecked(event.currentTarget.checked)}>
        Trust provider
      </DenCheckbox>
    ));
    const input = screen.getByRole<HTMLInputElement>("checkbox", { name: "Trust provider" });
    expect(input.classList.contains("control")).toBe(true);
    expect(input.closest("label")?.classList.contains("row")).toBe(true);
    expect(input.getAttribute("aria-invalid")).toBe("false");
    fireEvent.click(input);
    setDisabled(true);
    flush();
    expect(input.checked).toBe(true);
    expect(input.disabled).toBe(true);
    expect(input.getAttribute("aria-invalid")).toBe("true");
  });
});

describe("DenRadio", () => {
  it("groups named radios and forwards native props and change events", () => {
    const onChange = vi.fn();
    render(() => (
      <>
        <DenRadio
          name="scope"
          value="project"
          class="project-option"
          controlClass="project-radio"
          onChange={(event) => onChange(event.currentTarget.value)}
        >
          Project
        </DenRadio>
        <DenRadio name="scope" value="global">
          Global
        </DenRadio>
        <DenRadio name="scope" value="disabled" disabled>
          Disabled
        </DenRadio>
      </>
    ));
    const project = screen.getByRole("radio", {
      name: "Project",
    }) as HTMLInputElement;
    const global = screen.getByRole("radio", {
      name: "Global",
    }) as HTMLInputElement;
    const disabled = screen.getByRole<HTMLInputElement>("radio", { name: "Disabled" });
    expect(project.type).toBe("radio");
    expect(project.name).toBe("scope");
    expect(project.classList.contains("project-radio")).toBe(true);
    expect(project.labels?.[0]?.classList.contains("project-option")).toBe(true);
    expect(disabled.disabled).toBe(true);
    fireEvent.click(project);
    expect(project.checked).toBe(true);
    expect(onChange).toHaveBeenCalledOnce();
    expect(onChange).toHaveBeenCalledWith("project");
    disabled.click();
    expect(disabled.checked).toBe(false);
    expect(project.checked).toBe(true);
    fireEvent.click(global);
    expect(global.checked).toBe(true);
    expect(project.checked).toBe(false);
  });
});
