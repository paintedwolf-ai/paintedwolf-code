// @vitest-environment jsdom
import { flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import {
  EMPTY_APP_STATE_V1,
  PRODUCT_TEXT_SCALES,
  type ProductTextScale,
} from "../../../shared/app-state-types.ts";
import {
  LINUX_TEXT_SCALING_CATEGORY,
  effectiveTextScale,
  resetTextScaleForTests,
} from "../../platform/desktop/accessibility-text-size.ts";
import {
  getAppStateSnapshot,
  resetAppStateSnapshotForTests,
  setAppStateSnapshot,
} from "../../store/app-state-snapshot.ts";
import {
  DEFAULT_PRODUCT_TEXT_SCALE,
  productTextScale,
  resetProductTextScaleForTests,
  setProductTextScale,
  syncProductTextScaleFromSnapshot,
  textSizeHint,
} from "./text-scale-prefs.ts";

beforeEach(() => {
  resetAppStateSnapshotForTests();
  resetTextScaleForTests();
  resetProductTextScaleForTests();
});

afterEach(() => {
  document.documentElement.style.removeProperty("--den-text-scale");
});

describe("textSizeHint", () => {
  it("names the macOS accessibility text size it composes with", () => {
    expect(textSizeHint("macos", "UICTContentSizeCategoryL")).toContain(
      "Mac's accessibility text size",
    );
  });

  it("tells a Linux reader the desktop factor is already applied by the window", () => {
    expect(textSizeHint("linux", LINUX_TEXT_SCALING_CATEGORY)).toContain(
      "which the window already applies",
    );
  });

  it("claims no host composition elsewhere", () => {
    expect(textSizeHint("windows", "default")).toBe("Adjusts the app's reading size.");
    expect(textSizeHint(null, "default")).toBe("Adjusts the app's reading size.");
  });
});

describe("product text scale", () => {
  it("publishes every supported size to the root CSS variable and persists it without dropping sibling appearance prefs", async () => {
    setAppStateSnapshot({
      ...EMPTY_APP_STATE_V1,
      appearance: { mode: "dark", darkTheme: "acme/kit:nightshade" },
    });

    for (const scale of PRODUCT_TEXT_SCALES) {
      await setProductTextScale(scale);
      expect(productTextScale()).toBe(scale);
      expect(effectiveTextScale()).toBe(scale);
      expect(
        document.documentElement.style.getPropertyValue("--den-text-scale"),
      ).toBe(String(scale));
      expect(getAppStateSnapshot().appearance).toEqual(
        expect.objectContaining({
          mode: "dark",
          darkTheme: "acme/kit:nightshade",
          textScale: scale,
        }),
      );
    }
  });

  it("survives restart when synced from the persisted app-state snapshot", async () => {
    await setProductTextScale(1.15);
    const persisted = getAppStateSnapshot();

    resetTextScaleForTests();
    resetProductTextScaleForTests();
    flush();
    expect(productTextScale()).toBe(DEFAULT_PRODUCT_TEXT_SCALE);
    expect(
      document.documentElement.style.getPropertyValue("--den-text-scale"),
    ).toBe(String(DEFAULT_PRODUCT_TEXT_SCALE));

    setAppStateSnapshot(persisted);
    syncProductTextScaleFromSnapshot();
    flush();

    expect(productTextScale()).toBe(1.15);
    expect(effectiveTextScale()).toBe(1.15);
    expect(
      document.documentElement.style.getPropertyValue("--den-text-scale"),
    ).toBe("1.15");
  });

  it("ignores unsupported sizes on write and falls back to default on unsupported stored values", async () => {
    await setProductTextScale(1.3);

    for (const invalid of [0, 0.5, 2.5, Number.NaN]) {
      await setProductTextScale(invalid as ProductTextScale);
      expect(productTextScale()).toBe(1.3);
      expect(
        document.documentElement.style.getPropertyValue("--den-text-scale"),
      ).toBe("1.3");
      expect(getAppStateSnapshot().appearance?.textScale).toBe(1.3);
    }

    setAppStateSnapshot({
      ...EMPTY_APP_STATE_V1,
      appearance: { textScale: 2.5 as ProductTextScale },
    });
    syncProductTextScaleFromSnapshot();
    flush();
    expect(productTextScale()).toBe(DEFAULT_PRODUCT_TEXT_SCALE);
    expect(
      document.documentElement.style.getPropertyValue("--den-text-scale"),
    ).toBe(String(DEFAULT_PRODUCT_TEXT_SCALE));
  });
});
