// @vitest-environment jsdom
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { afterEach, describe, expect, it } from "vitest";

const chatDomainCss = readFileSync(resolve(import.meta.dirname, "chat-domain.css"), "utf8");

describe("chat-domain.css edge fades", () => {
  afterEach(() => {
    document.head.innerHTML = "";
    document.body.innerHTML = "";
  });

  it("keeps top and bottom fades hidden when data-fade-quiet is set alongside fade attributes", () => {
    const style = document.createElement("style");
    style.textContent = chatDomainCss;
    document.head.appendChild(style);

    const wrap = document.createElement("div");
    wrap.className = "den-chat-stream-wrap";
    wrap.setAttribute("data-fade-quiet", "");
    wrap.setAttribute("data-fade-top", "");
    wrap.setAttribute("data-fade-bottom", "");

    const topEdge = document.createElement("div");
    topEdge.className = "den-chat-stream-edge den-chat-stream-edge--top";
    const bottomEdge = document.createElement("div");
    bottomEdge.className = "den-chat-stream-edge den-chat-stream-edge--bottom";
    wrap.append(topEdge, bottomEdge);
    document.body.appendChild(wrap);

    expect(window.getComputedStyle(topEdge).opacity).toBe("0");
    expect(window.getComputedStyle(bottomEdge).opacity).toBe("0");

    wrap.removeAttribute("data-fade-quiet");
    expect(window.getComputedStyle(topEdge).opacity).toBe("1");
    expect(window.getComputedStyle(bottomEdge).opacity).toBe("1");
  });
});
