// @vitest-environment jsdom
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { render, screen } from "@solidjs/testing-library";
import { describe, expect, it } from "vitest";

const findStyles = readFileSync(
  join(import.meta.dirname, "../find-domain.css"),
  "utf8",
);

describe("find bar host orientation", () => {
  it("reserves the nav slot on the left in standard orientation and on the right when mirrored", () => {
    const standard = render(() => (
      <>
        <style>{findStyles}</style>
        <div class="den-shell">
          <div
            class="den-find-bar-host"
            data-testid="find-bar-host-standard"
            style={{ "--den-nav-slot-width": "252px" }}
          />
        </div>
      </>
    ));
    const standardStyle = getComputedStyle(
      screen.getByTestId("find-bar-host-standard"),
    );
    expect(standardStyle.left).toBe("252px");
    expect(standardStyle.right).toBe("0px");
    standard.unmount();

    const mirrored = render(() => (
      <>
        <style>{findStyles}</style>
        <div class="den-shell den-shell--orientation-mirrored">
          <div
            class="den-find-bar-host"
            data-testid="find-bar-host-mirrored"
            style={{ "--den-nav-slot-width": "252px" }}
          />
        </div>
      </>
    ));
    const mirroredStyle = getComputedStyle(
      screen.getByTestId("find-bar-host-mirrored"),
    );
    expect(mirroredStyle.left).toBe("0px");
    expect(mirroredStyle.right).toBe("252px");
    mirrored.unmount();
  });
});
