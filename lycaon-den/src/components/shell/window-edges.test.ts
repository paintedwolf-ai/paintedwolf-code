import { afterEach, describe, expect, it, vi } from "vitest";
import { WINDOW_CHROME_SIDES, type WindowChromeSide, type WindowEdgeChrome } from "../../platform/windows/window-chrome-layout.ts";
import {
  nativeWindowEdgeAttributes,
  windowEdgeAttributes,
  windowEdgeClaims,
  type WindowEdgeHost,
  type WindowEdgeLayout,
} from "./window-edges.ts";

const chrome = vi.hoisted(() => ({
  left: null as WindowEdgeChrome | null,
  right: null as WindowEdgeChrome | null,
}));
vi.mock("../../platform/windows/window-chrome-layout.ts", async (importOriginal) => ({
  ...await importOriginal<typeof import("../../platform/windows/window-chrome-layout.ts")>(),
  windowEdgeChrome: (side: WindowChromeSide) => chrome[side],
}));

afterEach(() => {
  chrome.left = null;
  chrome.right = null;
});

const split: WindowEdgeLayout = {
  navSide: null,
  split: true,
  stageOccupied: true,
  contextHidden: false,
  conversationHidden: false,
  stageSide: "left",
  narrowSurvivor: "chat",
  drawerSide: null,
};
function windowEdgeHosts(edge: "left" | "right", layout: WindowEdgeLayout) {
  const prev = chrome[edge];
  chrome[edge] = "drawn";
  try {
    let owner!: WindowEdgeHost;
    let narrow!: WindowEdgeHost;
    for (const host of ["nav", "stage", "chat", "drawer"] as const) {
      const claim = windowEdgeClaims(host, layout).find((c) => c.side === edge);
      if (claim?.owner) owner = host;
      if (claim?.narrow) narrow = host;
    }
    return { owner, narrow };
  } finally {
    chrome[edge] = prev;
  }
}
const hosts = (layout: WindowEdgeLayout) => [windowEdgeHosts("left", layout), windowEdgeHosts("right", layout)];

describe("window edge hosts", () => {
  it("gives a showing sidebar its own edge on either side", () => {
    expect(hosts({ ...split, navSide: "left" })).toEqual([
      { owner: "nav", narrow: "nav" }, { owner: "chat", narrow: "chat" },
    ]);
    expect(hosts({ ...split, navSide: "right", stageSide: "right" })).toEqual([
      { owner: "chat", narrow: "chat" }, { owner: "nav", narrow: "nav" },
    ]);
  });

  it("splits the edges between the columns and hands a dropped column's edge to the narrow survivor", () => {
    expect(hosts(split)).toEqual([{ owner: "stage", narrow: "chat" }, { owner: "chat", narrow: "chat" }]);
    expect(hosts({ ...split, stageSide: "right" })).toEqual([
      { owner: "chat", narrow: "chat" }, { owner: "stage", narrow: "chat" },
    ]);
    expect(hosts({ ...split, narrowSurvivor: "stage" })).toEqual([
      { owner: "stage", narrow: "stage" }, { owner: "chat", narrow: "stage" },
    ]);
  });

  it("gives the remaining column both edges when the other is hidden or absent", () => {
    const stage = { owner: "stage", narrow: "stage" };
    const chat = { owner: "chat", narrow: "chat" };
    expect(hosts({ ...split, conversationHidden: true })).toEqual([stage, stage]);
    expect(hosts({ ...split, contextHidden: true })).toEqual([chat, chat]);
    expect(hosts({ ...split, split: false })).toEqual([stage, stage]);
    expect(hosts({ ...split, split: false, stageOccupied: false })).toEqual([chat, chat]);
  });

  it("hands an open drawer the edge its column held on the drawer's side", () => {
    expect(hosts({ ...split, drawerSide: "right" })).toEqual([
      { owner: "stage", narrow: "chat" }, { owner: "drawer", narrow: "drawer" },
    ]);
    expect(hosts({ ...split, conversationHidden: true, drawerSide: "right" })).toEqual([
      { owner: "stage", narrow: "stage" }, { owner: "drawer", narrow: "drawer" },
    ]);
    expect(hosts({ ...split, split: false, drawerSide: "left" })).toEqual([
      { owner: "drawer", narrow: "drawer" }, { owner: "stage", narrow: "stage" },
    ]);
  });

  it("leaves the edge with the other column while the drawer's column is away from it", () => {
    // The conversation is on the left, so its drawer opens mid-window above the narrow band.
    expect(hosts({ ...split, stageSide: "right", drawerSide: "right" })).toEqual([
      { owner: "chat", narrow: "chat" }, { owner: "stage", narrow: "drawer" },
    ]);
  });

  it("never takes the sidebar's edge", () => {
    expect(windowEdgeHosts("right", { ...split, navSide: "right", stageSide: "right", drawerSide: "right" }))
      .toEqual({ owner: "nav", narrow: "nav" });
  });
});

describe("window edge claims", () => {
  it("claims only edges that carry controls, with how they reach the screen", () => {
    chrome.right = "drawn";
    expect(windowEdgeClaims("chat", split)).toEqual([{ side: "right", chrome: "drawn", owner: true, narrow: true }]);
    expect(windowEdgeClaims("stage", split)).toEqual([]);
    chrome.left = "native";
    chrome.right = null;
    expect(windowEdgeClaims("stage", split)).toEqual([{ side: "left", chrome: "native", owner: true, narrow: false }]);
    expect(windowEdgeClaims("chat", split)).toEqual([{ side: "left", chrome: "native", owner: false, narrow: true }]);
  });

  it("moves a column's claim to the drawer while it is open", () => {
    chrome.right = "drawn";
    const open = { ...split, drawerSide: "right" as const };
    expect(windowEdgeClaims("drawer", open)).toEqual([{ side: "right", chrome: "drawn", owner: true, narrow: true }]);
    expect(windowEdgeClaims("chat", open)).toEqual([]);
    expect(windowEdgeClaims("drawer", split)).toEqual([]);
  });
});

describe("every layout", () => {
  const sides = WINDOW_CHROME_SIDES;
  const flags = [false, true];
  const layouts: WindowEdgeLayout[] = [];
  for (const navSide of [null, ...sides])
    for (const isSplit of flags) for (const stageOccupied of flags)
      for (const contextHidden of flags) for (const conversationHidden of flags)
        for (const stageSide of sides) for (const narrowSurvivor of ["stage", "chat"] as const)
          for (const drawerSide of [null, ...sides]) {
            if (contextHidden && conversationHidden) continue;
            layouts.push({ navSide, split: isSplit, stageOccupied, contextHidden, conversationHidden, stageSide, narrowSurvivor, drawerSide });
          }

  it("gives each edge's controls to exactly one surface on each side of the narrow band", () => {
    chrome.left = "native";
    chrome.right = "drawn";
    const surfaces = ["nav", "stage", "chat", "drawer"] as const;
    for (const layout of layouts) {
      const claims = surfaces.flatMap((host) => windowEdgeClaims(host, layout));
      for (const side of sides) {
        const held = claims.filter((claim) => claim.side === side);
        expect(held.filter((claim) => claim.owner), JSON.stringify(layout)).toHaveLength(1);
        expect(held.filter((claim) => claim.narrow), JSON.stringify(layout)).toHaveLength(1);
      }
    }
  });

  it("keeps a showing sidebar's edge with the sidebar and gives a closed drawer none", () => {
    chrome.left = "drawn";
    chrome.right = "drawn";
    for (const layout of layouts) {
      if (layout.navSide) {
        expect(windowEdgeClaims("nav", layout), JSON.stringify(layout))
          .toEqual([{ side: layout.navSide, chrome: "drawn", owner: true, narrow: true }]);
      }
      const drawer = windowEdgeClaims("drawer", layout);
      expect(drawer.every((claim) => claim.side === layout.drawerSide), JSON.stringify(layout)).toBe(true);
    }
  });
});

describe("window edge attributes", () => {
  it("marks the edge, its chrome, and the side of the narrow band a partial claim holds on", () => {
    expect(windowEdgeAttributes({ side: "right", chrome: "drawn", owner: true, narrow: true })).toEqual({
      "data-window-edge": "right", "data-window-edge-chrome": "drawn",
      "data-narrow-only": undefined, "data-narrow-hidden": undefined,
    });
    expect(windowEdgeAttributes({ side: "left", chrome: "native", owner: false, narrow: true }))
      .toMatchObject({ "data-narrow-only": "", "data-narrow-hidden": undefined });
    expect(windowEdgeAttributes({ side: "left", chrome: "native", owner: true, narrow: false }))
      .toMatchObject({ "data-narrow-only": undefined, "data-narrow-hidden": "" });
    expect(windowEdgeAttributes(undefined)).toEqual({});
  });

  it("marks a header only for buttons the OS overlays on it", () => {
    expect(nativeWindowEdgeAttributes([{ side: "right", chrome: "drawn", owner: true, narrow: true }])).toEqual({});
    expect(nativeWindowEdgeAttributes([{ side: "left", chrome: "native", owner: true, narrow: true }]))
      .toMatchObject({ "data-window-edge": "left", "data-window-edge-chrome": "native" });
  });
});
