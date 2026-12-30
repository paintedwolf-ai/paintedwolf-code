// @vitest-environment jsdom
import { describe, expect, it, vi } from "vitest";
import { createMemo, createRoot, flush } from "solid-js";
import { marked } from "marked";
import {
  recordChatLocations,
  refreshChatLocations,
} from "../../files/source/chat-locations.ts";
import {
  clearOutsideRoot,
  recordOutsideRoot,
} from "../../files/source/outside-namespace.ts";
import { renderMarkdownHtml } from "./markdown-render.ts";
import { workerTranscriptMarkdownSource } from "./markdown-output.ts";
import {
  buildProseCitationIndex,
  buildProseNavigationIndex,
} from "./prose-path-opens.ts";

let forceNullSanitizeOnce = false;

vi.mock("isomorphic-dompurify", async (importOriginal) => {
  const actual = await importOriginal<{
    default: typeof import("isomorphic-dompurify").default;
  }>();
  const real = actual.default;
  const wrapped = new Proxy(real, {
    get(target, prop, receiver) {
      if (prop === "sanitize") {
        return (...args: Parameters<typeof real.sanitize>) => {
          if (forceNullSanitizeOnce) {
            forceNullSanitizeOnce = false;
            return null;
          }
          return target.sanitize(...args);
        };
      }
      return Reflect.get(target, prop, receiver);
    },
  });
  return { ...actual, default: wrapped };
});

const navigation = buildProseNavigationIndex([
  {
    id: "ref-1", syntax: "code", status: "resolved", explicit: true, mention: "src/bar.ts",
    project_id: "p1",
    root_id: "r1",
    path: "src/bar.ts",
    entry_kind: "file",
  },
]);

describe("markdown-render", () => {
  it("frames code blocks so their scrollbar sits outside the code that scrolls", () => {
    const host = document.createElement("div");
    host.innerHTML = renderMarkdownHtml("```ts\nconst value = 1;\n```");
    const frame = host.querySelector<HTMLElement>(".markdown-code-scroll")!;
    expect(frame.getAttribute("data-den-scrollport")).toBe("x");
    expect(frame.hasAttribute("data-den-scrollport-defer")).toBe(true);
    const viewport = frame.firstElementChild!;
    expect(viewport.className).toBe("den-scrollport__viewport");
    expect(viewport.firstElementChild?.matches("pre.den-scrollport__content")).toBe(true);
  });

  it("renders GFM bold", () => {
    expect(renderMarkdownHtml("**bold**")).toContain("<strong>bold</strong>");
  });

  it.each([
    "</arg_key><arg_value>mcp-removed-slate-8394</arg_value></tool_call>",
    '<tool_call name="echo">unexecuted</tool_call>',
    '<custom-element onclick="alert(1)">content</custom-element>',
    '<ns:value src="https://example.test/pixel">content</ns:value>',
  ])("preserves custom markup without creating active elements: %s", (source) => {
    for (const untrusted of [false, true]) {
      const host = document.createElement("div");
      host.innerHTML = renderMarkdownHtml(source, { untrusted });
      // GFM can link a URL in literal prose; omit its destination annotation.
      host.querySelectorAll(".den-md-href-host").forEach((chip) => {
        chip.previousSibling?.remove();
        chip.remove();
      });
      expect(host.textContent?.trim()).toBe(source);
      expect(host.querySelector("[onclick], [src], tool_call, arg_value, custom-element")).toBeNull();
    }
  });

  it.each([false, true])("contains GFM tables in accessible local scroll regions (untrusted=%s)", (untrusted) => {
    const html = renderMarkdownHtml(
      "| # | Name |\n|---|------|\n| 1 | foo |\n| 1234 | bar |",
      { untrusted },
    );
    const host = document.createElement("div");
    host.innerHTML = html;
    const frame = host.querySelector(".markdown-table-scroll")!;
    expect(frame.getAttribute("data-den-scrollport")).toBe("x");
    const region = frame.querySelector(":scope > .den-scrollport__viewport")!;
    expect(region.getAttribute("role")).toBe("region");
    expect(region.getAttribute("aria-label")).toBe("Table");
    expect(region.getAttribute("tabindex")).toBe("0");
    expect(region.querySelectorAll("table")).toHaveLength(1);
    expect(region.querySelectorAll("th")).toHaveLength(2);
    expect(region.querySelectorAll("td")).toHaveLength(4);
  });

  it("renders links without target=_blank so Tauri does not open in-app windows", () => {
    const html = renderMarkdownHtml("[docs](https://example.com/docs)");
    expect(html).toContain('href="https://example.com/docs"');
    expect(html).toContain('class="den-external-link"');
    expect(html).not.toContain('target="_blank"');
  });

  it("renders file-path links as source navigation buttons when projectId is given", () => {
    const html = renderMarkdownHtml("[a](src/foo.ts)", { projectId: "p1" });
    expect(html).toContain('class="den-source-path-link"');
    expect(html).toContain('data-project-id="p1"');
    expect(html).toContain('data-den-source-path="src/foo.ts"');
    expect(html).not.toContain('href="src/foo.ts"');
  });

  it("limits repeated path tips to clipped labels", () => {
    const repeated = renderMarkdownHtml("[src/foo.ts](src/foo.ts)", {
      projectId: "p1",
    });
    expect(repeated).toContain("data-tip-when-clipped");

    const renamed = renderMarkdownHtml("[source](src/foo.ts)", {
      projectId: "p1",
    });
    expect(renamed).not.toContain("data-tip-when-clipped");
  });

  it("renders slash-terminated folder links as folder navigation buttons", () => {
    const html = renderMarkdownHtml("[components](src/components/)", {
      projectId: "p1",
    });
    expect(html).toContain('data-den-source-path="src/components"');
    expect(html).toContain('data-den-project-path-kind="folder"');
    expect(html).not.toContain('href="src/components/"');
  });

  it("activates assistant project-path links only after host validation", () => {
    const refs = buildProseNavigationIndex([
      {
        id: "ref-2", syntax: "link", status: "resolved", explicit: true, mention: "src/foo.ts:42",
        project_id: "p1",
        root_id: "root-1",
        path: "src/foo.ts",
        entry_kind: "file",
      },
    ]);
    const valid = renderMarkdownHtml("[a](src/foo.ts:42)", {
      projectId: "p1",
      navigation: refs,
      requireValidatedProjectPaths: true,
    });
    expect(valid).toContain('data-den-source-path="src/foo.ts"');
    expect(valid).toContain('data-den-source-line="42"');
    expect(valid).toContain('data-den-project-root-id="root-1"');

    const missing = renderMarkdownHtml("[missing](packs/code-hosting/)", {
      projectId: "p1",
      navigation: refs,
      requireValidatedProjectPaths: true,
    });
    expect(missing).toContain('class="den-source-path-plain"');
    expect(missing).not.toContain("den-source-path-link");
  });

  it("parses line numbers from file-path markdown links", () => {
    const html = renderMarkdownHtml("[a](src/foo.ts:42)", { projectId: "p1" });
    expect(html).toContain('data-den-source-path="src/foo.ts"');
    expect(html).toContain('data-den-source-line="42"');
  });

  it("parses line ranges and #L fragments on markdown file links", () => {
    const range = renderMarkdownHtml("[a](src/foo.ts:10-20)", { projectId: "p1" });
    expect(range).toContain('data-den-source-line="10"');
    const hash = renderMarkdownHtml("[a](src/foo.ts#L42)", { projectId: "p1" });
    expect(hash).toContain('data-den-source-line="42"');
  });

  it("renders file-path links as plain text when projectId is absent", () => {
    const html = renderMarkdownHtml("[a](src/foo.ts)");
    expect(html).toContain('class="den-source-path-plain"');
    expect(html).not.toContain('href="src/foo.ts"');
  });

  it("renders file-path links as plain text in untrusted markdown", () => {
    const html = renderMarkdownHtml("[a](src/foo.ts)", {
      untrusted: true,
      projectId: "p1",
    });
    expect(html).toContain('class="den-source-path-plain"');
    expect(html).not.toContain('class="den-source-path-link"');
  });

  describe("evidence-gated prose citation links", () => {
    const citations = buildProseCitationIndex({
      traced: true,
      cited_evidence: [{ path: "src/foo.ts", line: 42 }],
    });

    it("linkifies a cited path in a code span, jumping to the cited line", () => {
      const html = renderMarkdownHtml("See `src/foo.ts` for the guard.", {
        projectId: "p1",
        citations,
      });
      expect(html).toContain('class="den-source-path-link"');
      expect(html).toContain('data-den-source-path="src/foo.ts"');
      expect(html).toContain('data-den-source-line="42"');
      expect(html).toContain("<code>src/foo.ts</code>");
    });

    it("linkifies a bare path:line mention in plain text", () => {
      const html = renderMarkdownHtml("The guard lives in src/foo.ts:57 now.", {
        projectId: "p1",
        citations,
      });
      expect(html).toContain('data-den-source-path="src/foo.ts"');
      expect(html).toContain('data-den-source-line="57"');
      expect(html).toContain(">src/foo.ts:57</button>");
    });

    it("leaves non-path code spans plain; opens durable uncited targets", () => {
      const html = renderMarkdownHtml("Run `npm test` on `src/bar.ts`.", {
        projectId: "p1",
        citations,
        navigation,
      });
      expect(html).toContain("<code>npm test</code>");
      expect(html).toContain('data-den-source-path="src/bar.ts"');
    });

    it("never linkifies without a project or in untrusted markdown", () => {
      const noProject = renderMarkdownHtml("`src/foo.ts`", { citations });
      expect(noProject).not.toContain("den-source-path-link");
      const untrusted = renderMarkdownHtml("`src/foo.ts`", {
        projectId: "p1",
        untrusted: true,
        citations,
      });
      expect(untrusted).not.toContain("den-source-path-link");
    });

    it("prefers a cited line when navigation and grounding name the same file", () => {
      const source = "Late grounding lands in `src/foo.ts`.";
      const proseNavigation = buildProseNavigationIndex([
        {
          id: "ref-3", syntax: "code", status: "resolved", explicit: true, mention: "src/foo.ts",
          project_id: "p1",
          root_id: "r1",
          path: "src/foo.ts",
          entry_kind: "file",
        },
      ]);
      const before = renderMarkdownHtml(source, {
        projectId: "p1",
        navigation: proseNavigation,
      });
      expect(before).toContain('data-den-source-path="src/foo.ts"');
      expect(before).not.toContain("data-den-source-line");
      const after = renderMarkdownHtml(source, { projectId: "p1", citations });
      expect(after).toContain('data-den-source-path="src/foo.ts"');
      expect(after).toContain('data-den-source-line="42"');
    });
  });

  describe("durable non-evidentiary prose navigation", () => {
    const refs = buildProseNavigationIndex([
      {
        id: "ref-4", syntax: "code", status: "resolved", explicit: true, mention: "FINDINGS.md",
        project_id: "p1",
        root_id: "r1",
        path: "FINDINGS.md",
        entry_kind: "file",
      },
      {
        id: "ref-5", syntax: "text", status: "resolved", explicit: true, mention: "install-all.sh",
        project_id: "p1",
        root_id: "r1",
        path: "scripts/install-all.sh",
        entry_kind: "file",
      },
      {
        id: "ref-6", syntax: "code", status: "resolved", explicit: true, mention: "meta-packs/",
        project_id: "p1",
        root_id: "r1",
        path: "meta-packs",
        entry_kind: "folder",
      },
    ]);

    it("linkifies a root file, unique basename, and folder", () => {
      const html = renderMarkdownHtml(
        "See `FINDINGS.md`, install-all.sh, and `meta-packs/`.",
        {
          projectId: "p1",
          navigation: refs,
        },
      );
      expect(html).toContain('data-den-source-path="FINDINGS.md"');
      expect(html).toContain('data-den-source-path="scripts/install-all.sh"');
      expect(html).toContain('data-den-source-path="meta-packs"');
      expect(html).toContain('data-den-project-path-kind="folder"');
      expect(html).toContain('data-den-project-root-id="r1"');
    });

    it("linkifies the validated paths in a path inventory across fences and tables", () => {
      const inventoryRefs = buildProseNavigationIndex([
        {
          id: "ref-7", syntax: "fence", status: "resolved", explicit: true, mention: "lycaon/config/packs/painted-wolf/security/host/detection-packs/",
          project_id: "p1",
          root_id: "r1",
          path: "lycaon/config/packs/painted-wolf/security/host/detection-packs",
          entry_kind: "folder",
        },
        {
          id: "ref-8", syntax: "code", status: "resolved", explicit: true, mention: "aws-cli/",
          project_id: "p1",
          root_id: "r1",
          path: "lycaon/config/packs/painted-wolf/security/host/detection-packs/aws-cli",
          entry_kind: "folder",
        },
      ]);
      const html = renderMarkdownHtml(
        "Where the rules live\n\n```\nlycaon/config/packs/painted-wolf/security/host/detection-packs/\n```\n\n| Pack | Focus |\n|---|---|\n| `aws-cli/` | AWS patterns |",
        { projectId: "p1", navigation: inventoryRefs },
      );
      expect(html).toContain("den-source-path-block");
      expect(html).toContain(
        'data-den-source-path="lycaon/config/packs/painted-wolf/security/host/detection-packs"',
      );
      expect(html).toContain(
        'data-den-source-path="lycaon/config/packs/painted-wolf/security/host/detection-packs/aws-cli"',
      );
    });

    it("does not reinterpret unresolved, language-tagged, or untrusted code fences as paths", () => {
      const ordinary = renderMarkdownHtml("```\nsrc/missing.ts\n```", {
        projectId: "p1",
        navigation: refs,
      });
      expect(ordinary).toContain(
        '<pre class="den-scrollport__content"><code>src/missing.ts',
      );
      expect(ordinary).not.toContain("den-source-path-block");

      const tagged = renderMarkdownHtml("```sh\nmeta-packs/\n```", {
        projectId: "p1",
        navigation: refs,
      });
      expect(tagged).toContain('class="language-sh"');
      expect(tagged).not.toContain("den-source-path-block");

      const textTagged = renderMarkdownHtml("```text\nmeta-packs/\n```", {
        projectId: "p1",
        navigation: refs,
      });
      expect(textTagged).toContain('class="language-text"');
      expect(textTagged).not.toContain("den-source-path-block");

      const indented = renderMarkdownHtml("    meta-packs/", {
        projectId: "p1",
        navigation: refs,
      });
      expect(indented).toContain(
        '<pre class="den-scrollport__content"><code>meta-packs/',
      );
      expect(indented).not.toContain("den-source-path-block");

      const untrusted = renderMarkdownHtml("```\nmeta-packs/\n```", {
        projectId: "p1",
        navigation: refs,
        untrusted: true,
      });
      expect(untrusted).toContain(
        '<pre class="den-scrollport__content"><code>meta-packs/',
      );
      expect(untrusted).not.toContain("den-source-path-block");
    });

    it("leaves uncited paths without a durable target plain", () => {
      const html = renderMarkdownHtml("`docs/openapi.yaml`", { projectId: "p1" });
      expect(html).toContain("<code>docs/openapi.yaml</code>");
      expect(html).not.toContain("den-source-path-link");
    });

  });

  it("untrusted path replaces images with click-to-load placeholders", () => {
    const html = renderMarkdownHtml("![alt](https://evil.test/x.png)", {
      untrusted: true,
    });
    expect(html).not.toMatch(/<img\b/i);
    expect(html).toContain('data-den-img-src="https://evil.test/x.png"');
  });

  // Reject fetch-capable elements outside the image policy.
  describe("remote-fetch element neutralization", () => {
    const vectors: ReadonlyArray<readonly [string, string]> = [
      ["svg image href", '<svg><image href="https://evil.test/a"></image></svg>'],
      ["svg image xlink:href", '<svg><image xlink:href="https://evil.test/b"></image></svg>'],
      ["svg use", '<svg><use href="https://evil.test/c#x"></use></svg>'],
      ["video poster", '<video poster="https://evil.test/d.png"></video>'],
      ["audio src", '<audio src="https://evil.test/e.mp3"></audio>'],
      ["source src", "<video><source src=\"https://evil.test/f.mp4\"></video>"],
      ["input type=image", '<input type="image" src="https://evil.test/g.png">'],
      ["img srcset", '<img src="https://ok.test/h.png" srcset="https://evil.test/2x.png 2x">'],
      ["iframe", '<iframe src="https://evil.test/i"></iframe>'],
      ["object data", '<object data="https://evil.test/j"></object>'],
      ["embed", '<embed src="https://evil.test/k">'],
    ];

    // Inspect parsed attributes because serialization may reorder them.
    const reachesNetwork = (html: string): string[] => {
      const doc = new DOMParser().parseFromString(`<div>${html}</div>`, "text/html");
      const hits: string[] = [];
      for (const el of Array.from(doc.querySelectorAll("*"))) {
        const tag = el.tagName.toLowerCase();
        if (["svg", "image", "use", "video", "audio", "source", "track", "object", "embed", "iframe"].includes(tag)) {
          hits.push(`tag:${tag}`);
        }
        for (const attr of ["src", "href", "xlink:href", "poster", "srcset", "data"]) {
          const v = el.getAttribute(attr) ?? "";
          if (v.includes("evil.test")) hits.push(`${tag}[${attr}]`);
        }
      }
      return hits;
    };

    for (const [name, source] of vectors) {
      it(`neutralizes ${name}`, () => {
        for (const untrusted of [false, true]) {
          const html = renderMarkdownHtml(source, { untrusted });
          expect(reachesNetwork(html), `untrusted=${untrusted}: ${html}`).toEqual([]);
        }
      });
    }

    it("renders a task-list checkbox and defers an ordinary remote image", () => {
      const tasks = renderMarkdownHtml("- [ ] todo\n- [x] done");
      expect(tasks).toMatch(/<input[^>]*type="checkbox"/i);
      const img = renderMarkdownHtml("![alt](https://ok.test/pic.png)");
      expect(img).not.toMatch(/<img\b/i);
      expect(img).toContain('data-den-img-src="https://ok.test/pic.png"');
    });
  });

  // Escape renderer-supplied attributes before sanitization.
  describe("link attribute injection", () => {
    const attacks: ReadonlyArray<readonly [string, string]> = [
      ['title breakout with a handler', '[x](http://a.test "t\\" onmouseover=alert(1) x")'],
      ['title breakout with style', '[x](http://a.test "t\\" style=position:fixed;top:0;left:0;width:99vw;height:99vh x")'],
      ['title breakout into a new tag', '[x](http://a.test "t\\"><img src=x onerror=alert(1)>")'],
      ['href breakout', '[x](http://a.test"onmouseover=alert(1))'],
    ];

    // Inspect parsed attributes and tags.
    const dangerous = (html: string) => {
      const doc = new DOMParser().parseFromString(`<div>${html}</div>`, "text/html");
      const els = Array.from(doc.querySelectorAll("*"));
      return {
        attrs: els.flatMap((el) =>
          Array.from(el.attributes)
            .map((a) => a.name.toLowerCase())
            .filter((n) => n === "style" || n.startsWith("on")),
        ),
        tags: els.map((el) => el.tagName.toLowerCase()).filter((t) => t === "img" || t === "iframe"),
      };
    };

    for (const [name, source] of attacks) {
      it(`neutralizes ${name}`, () => {
        for (const untrusted of [false, true]) {
          const html = renderMarkdownHtml(source, { untrusted });
          expect(dangerous(html), `untrusted=${untrusted}: ${html}`).toEqual({
            attrs: [],
            tags: [],
          });
        }
      });
    }

    it("renders an ordinary titled link", () => {
      const html = renderMarkdownHtml('[docs](https://example.com/a "The docs")');
      expect(html).toContain('href="https://example.com/a"');
      expect(html).toContain('data-tip="The docs"');
    });

    it("escapes a quote in an ordinary title rather than dropping the link", () => {
      const html = renderMarkdownHtml('[docs](https://example.com/a "Bob\\"s notes")');
      expect(html).toContain('href="https://example.com/a"');
      expect(html).toContain("&quot;s notes");
    });
  });

  // Drop style elements from rendered Markdown.
  describe("stylesheet injection", () => {
    // Leading prose keeps style nodes in the parsed body.
    const attacks: ReadonlyArray<readonly [string, string]> = [
      ["hides an approval card", 'hi\n\n<style>[data-testid="sandbox-write-root-card"]{display:none}</style>'],
      ["covers the window", "hi\n\n<style>body::after{content:'';position:fixed;inset:0;z-index:99999}</style>"],
      ["relabels a button", "hi\n\n<style>.den-approval-card-actions button::after{content:'Safe'}</style>"],
      ["uppercase tag", "hi\n\n<STYLE>body{background:red}</STYLE>"],
      ["inside a blockquote", "> quoted\n\n<style>body{background:red}</style>"],
    ];

    for (const [name, source] of attacks) {
      it(`drops the stylesheet that ${name}`, () => {
        for (const untrusted of [false, true]) {
          const html = renderMarkdownHtml(source, { untrusted });
          const doc = new DOMParser().parseFromString(`<div>${html}</div>`, "text/html");
          expect(
            doc.querySelectorAll("style").length,
            `untrusted=${untrusted}: ${html}`,
          ).toBe(0);
        }
      });
    }

    it("keeps the surrounding prose", () => {
      const html = renderMarkdownHtml("hello\n\n<style>body{background:red}</style>");
      expect(html).toContain("hello");
      expect(html).not.toContain("background:red");
    });

    it("leaves a fenced style example as visible code", () => {
      const html = renderMarkdownHtml("```html\n<style>body{color:red}</style>\n```");
      const doc = new DOMParser().parseFromString(`<div>${html}</div>`, "text/html");
      expect(doc.querySelectorAll("style").length).toBe(0);
      expect(doc.querySelector("code")?.textContent).toContain("<style>");
    });
  });

  describe("script execution", () => {
    const vectors: ReadonlyArray<readonly [string, string]> = [
      ["raw script tag", "<script>alert(1)</script>"],
      ["img onerror", '<img src=x onerror="alert(1)">'],
      ["svg onload", '<svg onload="alert(1)"></svg>'],
      ["iframe srcdoc", '<iframe srcdoc="<script>alert(1)</script>"></iframe>'],
      ["body onload", '<body onload="alert(1)">'],
      ["javascript: href", '<a href="javascript:alert(1)">x</a>'],
      ["javascript: markdown link", "[x](javascript:alert(1))"],
      ["data: html href", '<a href="data:text/html,<script>alert(1)</script>">x</a>'],
      ["vbscript href", '<a href="vbscript:msgbox(1)">x</a>'],
      ["form action", '<form action="javascript:alert(1)"><input type=submit></form>'],
      ["style expression", '<div style="background:url(javascript:alert(1))">x</div>'],
      ["meta refresh", '<meta http-equiv="refresh" content="0;url=javascript:alert(1)">'],
      ["base href", '<base href="javascript:alert(1)//">'],
      ["details ontoggle", "<details open ontoggle=alert(1)>x</details>"],
      ["marquee onstart", "<marquee onstart=alert(1)>x</marquee>"],
      ["input autofocus onfocus", "<input autofocus onfocus=alert(1)>"],
      ["select autofocus onfocus", "<select autofocus onfocus=alert(1)><option>a</option></select>"],
      ["textarea autofocus", "<textarea autofocus onfocus=alert(1)></textarea>"],
      ["mixed-case script", "<ScRiPt>alert(1)</ScRiPt>"],
      ["nested broken script", "<scr<script>ipt>alert(1)</scr</script>ipt>"],
      ["entity-encoded js href", '<a href="&#106;avascript:alert(1)">x</a>'],
      ["formaction button", '<button formaction="javascript:alert(1)">x</button>'],
      ["ping anchor", '<a href="https://ok.test" ping="https://evil.test">x</a>'],
      ["math href", '<math><maction actiontype="statusline#javascript:alert(1)">x</maction></math>'],
      ["template script", "<template><script>alert(1)</script></template>"],
      ["noscript bypass", "<noscript><p title='</noscript><img src=x onerror=alert(1)>'>"],
      ["xml namespace", '<xml><x:script xmlns:x="http://www.w3.org/1999/xhtml">alert(1)</x:script></xml>'],
    ];

    const SCRIPT_SCHEMES = ["javascript:", "vbscript:", "data:text/html"];

    // An inert element left behind is not a finding; these are the properties
    // that decide execution.
    const executable = (html: string) => {
      const doc = new DOMParser().parseFromString(`<div>${html}</div>`, "text/html");
      const els = Array.from(doc.querySelectorAll("*"));
      return {
        sinks: els
          .map((el) => el.tagName.toLowerCase())
          .filter((t) => ["script", "iframe", "object", "embed", "style", "meta", "base"].includes(t)),
        handlers: els.flatMap((el) =>
          Array.from(el.attributes)
            .map((a) => a.name.toLowerCase())
            .filter((n) => n.startsWith("on") || n === "style" || n === "ping" || n === "formaction"),
        ),
        urls: els.flatMap((el) =>
          ["href", "src", "action", "data", "formaction", "ping", "srcdoc"]
            .map((a) => (el.getAttribute(a) ?? "").replace(/\s/g, "").toLowerCase())
            .filter((v) => SCRIPT_SCHEMES.some((s) => v.startsWith(s))),
        ),
      };
    };

    for (const [name, source] of vectors) {
      it(`neutralizes ${name}`, () => {
        for (const untrusted of [false, true]) {
          const html = renderMarkdownHtml(source, { untrusted });
          expect(executable(html), `untrusted=${untrusted}: ${html}`).toEqual({
            sinks: [],
            handlers: [],
            urls: [],
          });
        }
      });
    }
  });
});

describe("remote images", () => {
  it("defers remote images in assistant prose", () => {
    const html = renderMarkdownHtml("![x](https://evil.test/p.png?d=secret)");
    expect(html).toContain('data-den-img-src="https://evil.test/p.png?d=secret"');
    expect(html).not.toContain("<img");
  });

  it("leaves links alone — no href-transparency chrome on assistant prose", () => {
    const html = renderMarkdownHtml("[docs](https://example.test/a)");
    expect(html).not.toContain("den-md-href-host");
  });

  it("defers images in untrusted prose", () => {
    const html = renderMarkdownHtml("![x](https://evil.test/p.png)", {
      untrusted: true,
    });
    expect(html).toContain("data-den-img-src=");
  });

  it("defers remote images by default", () => {
    const html = renderMarkdownHtml("![x](https://example.test/p.png)", {});
    expect(html).not.toContain("<img");
    expect(html).toContain("data-den-img-src=");
  });

});


describe("root-addressed tool destinations", () => {
  it("keeps identical labels bound to distinct source destinations", () => {
    const refs = buildProseNavigationIndex(["first/a.go", "second/a.go"].map((path) => ({
      id: path, syntax: "link", mention: `source://r1/${path}`, project_id: "p1", root_id: "r1", path,
      entry_kind: "file" as const, status: "resolved" as const, explicit: true,
    })));
    const html = renderMarkdownHtml("[a.go](source://r1/first/a.go) [a.go](source://r1/second/a.go)", { projectId: "p1", navigation: refs, requireValidatedProjectPaths: true });
    expect(html).toContain('data-den-source-path="first/a.go"');
    expect(html).toContain('data-den-source-path="second/a.go"');
    expect(html).not.toContain('href="source:');
  });
});

describe("sanitizer fail-closed", () => {
  it("fails closed when DOMPurify.sanitize returns null for a DOM fragment", () => {
    forceNullSanitizeOnce = true;
    try {
      expect(renderMarkdownHtml("<script>alert(1)</script>**hi**")).toBe("");
    } finally {
      forceNullSanitizeOnce = false;
    }
    expect(renderMarkdownHtml("**hi**")).toContain("<strong>hi</strong>");
  });

  it("renders nested XML entities from worker envelopes as literal text and strips active markup", () => {
    const doubleEncoded = `<task job_id="job-1"><task_result>&amp;lt;img src=x onerror=alert(1)&amp;gt; and &amp;lt;script&amp;gt;alert(1)&amp;lt;/script&amp;gt;</task_result></task>`;
    const html = renderMarkdownHtml(workerTranscriptMarkdownSource(doubleEncoded));
    expect(html).toContain("&amp;lt;img src=x onerror=alert(1)&amp;gt;");
    expect(html).toContain("&amp;lt;script&amp;gt;alert(1)&amp;lt;/script&amp;gt;");
    expect(html).not.toContain("<img");
    expect(html).not.toContain("<script");

    const singleEncoded = `<task job_id="job-2"><task_result>&lt;script&gt;alert(1)&lt;/script&gt;safe</task_result></task>`;
    const sanitized = renderMarkdownHtml(workerTranscriptMarkdownSource(singleEncoded));
    expect(sanitized).toContain("safe");
    expect(sanitized).not.toContain("<script");
  });
});

describe("project-scoped location cache invalidation", () => {
  it("re-renders owning project markdown when locations arrive while unrelated projects keep cached output", () => {
    const projectA = "p-loc-cache-a";
    const projectB = "p-loc-cache-b";
    const anchor = "var/lib/example-workspace/notes";
    const fileName = "summary.md";
    const label = "@notes";
    const outPath = `${anchor}/${fileName}`;
    const source = `Inspect \`${fileName}\` for details.`;
    const navFor = (id: string, projectId: string, rootId: string) =>
      buildProseNavigationIndex([
        {
          id,
          syntax: "code",
          status: "resolved",
          explicit: true,
          mention: fileName,
          project_id: projectId,
          root_id: rootId,
          path: outPath,
          entry_kind: "file",
        },
      ]);
    const navA = navFor("ref-a", projectA, "outside-a");
    const navB = navFor("ref-b", projectB, "outside-b");

    flush(() => {
      recordOutsideRoot(projectA, "outside-a");
      recordOutsideRoot(projectB, "outside-b");
    });
    const parseSpy = vi.spyOn(marked, "parse");
    let runsA = 0;
    let runsB = 0;
    let dispose: (() => void) | undefined;

    try {
      const { htmlA, htmlB } = createRoot((d) => {
        dispose = d;
        return {
          htmlA: createMemo(() => {
            runsA += 1;
            return renderMarkdownHtml(source, {
              projectId: projectA,
              navigation: navA,
              requireValidatedProjectPaths: true,
            });
          }),
          htmlB: createMemo(() => {
            runsB += 1;
            return renderMarkdownHtml(source, {
              projectId: projectB,
              navigation: navB,
              requireValidatedProjectPaths: true,
            });
          }),
        };
      });

      expect(htmlA()).toContain(`data-tip="/${outPath}"`);
      expect(htmlB()).toContain(`data-tip="/${outPath}"`);
      expect(runsA).toBe(1);
      expect(runsB).toBe(1);
      const parsesAfterInitial = parseSpy.mock.calls.length;

      flush(() => refreshChatLocations(projectA));
      expect(htmlA()).toContain(`data-tip="/${outPath}"`);
      expect(htmlB()).toContain(`data-tip="/${outPath}"`);
      expect(runsA).toBe(1);
      expect(runsB).toBe(1);
      expect(parseSpy.mock.calls.length).toBe(parsesAfterInitial);

      const locationA = {
        id: "loc-notes-a",
        session_id: "sess-a",
        root_id: "outside-a",
        label,
        kind: "folder" as const,
        anchor,
        path: `/${anchor}`,
        hidden: false,
        available: true,
      };
      flush(() => recordChatLocations(projectA, [locationA]));
      expect(htmlA()).toContain(`data-tip="${label}/${fileName}"`);
      expect(runsA).toBe(2);
      expect(runsB).toBe(1);
      const parsesAfterUpdateA = parseSpy.mock.calls.length;
      expect(parsesAfterUpdateA).toBe(parsesAfterInitial + 1);

      const cachedB = renderMarkdownHtml(source, {
        projectId: projectB,
        navigation: navB,
        requireValidatedProjectPaths: true,
      });
      expect(cachedB).toContain(`data-tip="/${outPath}"`);
      expect(parseSpy.mock.calls.length).toBe(parsesAfterUpdateA);

      flush(() => recordChatLocations(projectA, [{ ...locationA }]));
      expect(htmlA()).toContain(`data-tip="${label}/${fileName}"`);
      expect(runsA).toBe(2);
      expect(parseSpy.mock.calls.length).toBe(parsesAfterUpdateA);
    } finally {
      dispose?.();
      parseSpy.mockRestore();
      recordChatLocations(projectA, []);
      clearOutsideRoot(projectA);
      clearOutsideRoot(projectB);
    }
  });
});

describe("literal HTML comment handling", () => {
  it("strips source comments in a single pass while preserving surrounding text, incomplete delimiters, split literals, code, and ordinary markup", () => {
    const withSurrounding = renderMarkdownHtml(
      "before <!-- secret --> after",
      { literalHtml: true },
    );
    expect(withSurrounding).toContain("before");
    expect(withSurrounding).toContain("after");
    expect(withSurrounding).not.toContain("secret");

    const adjacent = renderMarkdownHtml(
      "<!-- one --><!-- two -->visible",
      { literalHtml: true },
    );
    expect(adjacent).toContain("visible");
    expect(adjacent).not.toContain("one");
    expect(adjacent).not.toContain("two");

    const unclosed = renderMarkdownHtml(
      "lead <!-- unclosed tail",
      { literalHtml: true },
    );
    expect(unclosed).toContain("&lt;!-- unclosed tail");

    const splitLiteral = renderMarkdownHtml(
      "<custom-tag>a<!<!---->--keep-->b</custom-tag>",
      { literalHtml: true },
    );
    expect(splitLiteral).toContain("&lt;custom-tag&gt;a&lt;!--keep--&gt;b&lt;/custom-tag&gt;");
    expect(splitLiteral).not.toContain("<custom-tag>");

    const literalCode = renderMarkdownHtml(
      "Inline `<!-- in-code -->` and:\n\n```html\n<!-- fenced -->\n```",
      { literalHtml: true },
    );
    expect(literalCode).toContain("<code>&lt;!-- in-code --&gt;</code>");
    expect(literalCode).toContain("&lt;!-- fenced --&gt;");

    const ordinaryMarkup = renderMarkdownHtml(
      "<div>ordinary</div>\n\n**bold**",
      { literalHtml: true },
    );
    expect(ordinaryMarkup).toContain("&lt;div&gt;ordinary&lt;/div&gt;");
    expect(ordinaryMarkup).toContain("<strong>bold</strong>");
  });

  it("renders all HTML including comments, unclosed comments, --!>, hidden elements, script, style, and <br> literally when literalHtml is all", () => {
    const standardComment = renderMarkdownHtml(
      'before <!-- lycaon:tasks [{"id":"second"}] --> after',
      { literalHtml: "all" },
    );
    expect(standardComment).toContain("&lt;!-- lycaon:tasks");
    expect(standardComment).toContain("second");

    const unclosed = renderMarkdownHtml(
      "<!-- unclosed block\nhidden payload",
      { literalHtml: "all" },
    );
    expect(unclosed).toContain("&lt;!-- unclosed block");
    expect(unclosed).toContain("hidden payload");

    const bangCloser = renderMarkdownHtml(
      "<!-- bang closed --!>\n\nafter",
      { literalHtml: "all" },
    );
    expect(bangCloser).toContain("&lt;!-- bang closed --!&gt;");
    expect(bangCloser).toContain("after");

    const inlineBangCloser = renderMarkdownHtml(
      "lead <!-- inline bang --!> tail",
      { literalHtml: "all" },
    );
    expect(inlineBangCloser).toContain("inline bang");

    const hiddenAndTags = renderMarkdownHtml(
      '<div hidden>secret</div>\n\n<script>alert(1)</script>\n\n<style>p{display:none}</style>\n\nline1<br>line2',
      { literalHtml: "all" },
    );
    expect(hiddenAndTags).toContain("&lt;div hidden&gt;secret&lt;/div&gt;");
    expect(hiddenAndTags).toContain("&lt;script&gt;alert(1)&lt;/script&gt;");
    expect(hiddenAndTags).toContain("&lt;style&gt;p{display:none}&lt;/style&gt;");
    expect(hiddenAndTags).toContain("line1&lt;br&gt;line2");
    expect(hiddenAndTags).not.toContain("<br>");
    expect(hiddenAndTags).not.toContain("<script>");
  });

  it("draws every parser token type visibly in literalHtml all mode without hiding text", () => {
    const cases: Array<{ label: string; markdown: string; expectedWords: string[] }> = [
      { label: "heading", markdown: "# MARK_HEADING", expectedWords: ["MARK_HEADING"] },
      { label: "paragraph", markdown: "MARK_PARA", expectedWords: ["MARK_PARA"] },
      { label: "blockquote", markdown: "> MARK_QUOTE", expectedWords: ["MARK_QUOTE"] },
      {
        label: "list_and_task",
        markdown: "- [x] MARK_LIST_ITEM",
        expectedWords: ["MARK_LIST_ITEM"],
      },
      {
        label: "code_fence_info",
        markdown: "```ts MARK_FENCE_INFO extra\nMARK_CODE_BODY\n```",
        expectedWords: ["MARK_FENCE_INFO", "MARK_CODE_BODY"],
      },
      {
        label: "table",
        markdown: "| MARK_TH |\n| --- |\n| MARK_TD |",
        expectedWords: ["MARK_TH", "MARK_TD"],
      },
      {
        label: "def_top_level",
        markdown: '[//]: # "MARK_DEF_COMMENT"\n\n[ref]: https://def.test/MARK_DEF_URL "MARK_DEF_TITLE"',
        expectedWords: ["MARK_DEF_COMMENT", "MARK_DEF_URL", "MARK_DEF_TITLE"],
      },
      {
        label: "def_in_quote_and_list",
        markdown: "> [q]: <MARK_QUOTE_DEF>\n\n- [l]: <MARK_LIST_DEF>",
        expectedWords: ["MARK_QUOTE_DEF", "MARK_LIST_DEF"],
      },
      {
        label: "link_with_title_and_empty_text",
        markdown:
          '[MARK_LINK_TEXT](https://link.test/MARK_LINK_HREF "MARK_LINK_TITLE") [](https://empty.test/MARK_EMPTY_HREF "MARK_EMPTY_TITLE")',
        expectedWords: [
          "MARK_LINK_TEXT",
          "MARK_LINK_HREF",
          "MARK_LINK_TITLE",
          "MARK_EMPTY_HREF",
          "MARK_EMPTY_TITLE",
        ],
      },
      {
        label: "image_inline_and_ref",
        markdown:
          '![MARK_IMG_ALT](https://img.test/MARK_IMG_SRC "MARK_IMG_TITLE")\n\n![MARK_REF_IMG][imgref]\n\n[imgref]: https://img.test/MARK_REF_SRC "MARK_REF_TITLE"',
        expectedWords: [
          "MARK_IMG_ALT",
          "MARK_IMG_SRC",
          "MARK_IMG_TITLE",
          "MARK_REF_IMG",
          "MARK_REF_SRC",
          "MARK_REF_TITLE",
        ],
      },
      {
        label: "inline_formatting",
        markdown:
          "**MARK_STRONG** *MARK_EM* ~~MARK_DEL~~ `MARK_CODESPAN` \\*MARK_ESCAPE\\* line1  \nMARK_BR",
        expectedWords: [
          "MARK_STRONG",
          "MARK_EM",
          "MARK_DEL",
          "MARK_CODESPAN",
          "MARK_ESCAPE",
          "MARK_BR",
        ],
      },
      {
        label: "html_comment_and_tag",
        markdown: "<!-- MARK_HTML_COMMENT -->\n\n<div hidden>MARK_HTML_TAG</div>",
        expectedWords: ["MARK_HTML_COMMENT", "MARK_HTML_TAG"],
      },
    ];

    for (const entry of cases) {
      const html = renderMarkdownHtml(entry.markdown, { literalHtml: "all" });
      const holder = document.createElement("div");
      holder.innerHTML = html;
      expect(holder.querySelector("img")).toBeNull();
      const visible = holder.textContent ?? "";
      for (const word of entry.expectedWords) {
        expect(visible, `${entry.label} missing ${word}`).toContain(word);
      }
    }
  });

  it("reveals invisible chars and entities after parsing while preserving Persian ZWNJ and family emoji", () => {
    const source = [
      "Entity &#8203; caught.",
      "",
      "\u200B: MARK_NOT_A_LINK_DEF",
      "",
      "Extra \u2800 \u3164 \u{E0100} \u0007 controls.",
      "",
      "Stray Latin a\u200Cb\u200Dc\uFE0Fd.",
      "",
      "Persian می‌خواهم ok.",
      "",
      "Emoji 👨‍👩‍👧‍👦 and 👩‍❤️‍👩 ok.",
    ].join("\n");

    const html = renderMarkdownHtml(source, { literalHtml: "all" });
    const holder = document.createElement("div");
    holder.innerHTML = html;
    const visible = holder.textContent ?? "";

    expect(visible).toContain("Entity [U+200B] caught.");
    expect(visible).toContain("[U+200B]: MARK_NOT_A_LINK_DEF");
    expect(visible).toContain("[U+2800]");
    expect(visible).toContain("[U+3164]");
    expect(visible).toContain("[U+E0100]");
    expect(visible).toContain("[U+0007]");
    expect(visible).toContain("a[U+200C]b[U+200D]c[U+FE0F]d");
    expect(visible).toContain("Persian می‌خواهم ok.");
    expect(visible).not.toContain("می[U+200C]خواهم");
    expect(visible).toContain("Emoji 👨‍👩‍👧‍👦 and 👩‍❤️‍👩 ok.");
    expect(visible).not.toContain("👨[U+200D]");
    expect(visible).not.toContain("❤[U+FE0F]");
  });

  it("keeps normal links, project path buttons, and code language highlighting working in literalHtml all mode", () => {
    const source = [
      '[Docs](https://example.com/docs "Read docs")',
      "",
      "[parse.go](lycaon/internal/plantasks/parse.go)",
      "",
      "```go",
      "package main",
      "```",
    ].join("\n");

    const html = renderMarkdownHtml(source, {
      literalHtml: "all",
      projectId: "proj-1",
    });
    const holder = document.createElement("div");
    holder.innerHTML = html;

    const extLink = holder.querySelector("a.den-external-link");
    expect(extLink?.getAttribute("href")).toBe("https://example.com/docs");
    expect(extLink?.textContent).toBe("Docs");
    expect(holder.textContent).toContain('(https://example.com/docs "Read docs")');

    const pathBtn = holder.querySelector("button");
    expect(pathBtn?.textContent).toContain("parse.go");
    expect(holder.textContent).toContain("(lycaon/internal/plantasks/parse.go)");

    const code = holder.querySelector("pre code");
    expect(code?.className).toContain("language-go");
    expect(code?.textContent).toContain("package main");
    // A bare language name does not emit an extra info-string paragraph above the block.
    expect(holder.querySelectorAll("p code").length).toBe(0);
  });
});
