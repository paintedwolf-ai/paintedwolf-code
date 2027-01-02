import DOMPurify from "isomorphic-dompurify";
import { ByteCache } from "../../utils/byte-cache.ts";
import { escapeHtml } from "./html-escape.ts";
import { marked, type Token, type Tokens, type TokensList } from "marked";
import { wrapInScrollportFrame } from "../../platform/scrolling/scrollport-frame-dom.ts";
import { measureSync } from "../stream/den-main-thread-perf.ts";
import { transformSanitizedMarkdown } from "./untrusted-markdown.ts";
import { chatLocationsVersion } from "../../files/source/chat-locations.ts";
import { outsideRootId } from "../../files/source/outside-namespace.ts";
import {
  isProjectPathHref,
  renderMarkdownProjectPathLink,
} from "./markdown-project-path-link.ts";
import {
  linkifyProsePathsInText,
  navigationOccurrence,
  renderNavigationRequest,
  renderProsePathBlock,
  renderProsePathCodespan,
  resolveProsePathTarget,
  type ProseCitationIndex,
  type ProseNavigationIndex,
} from "./prose-path-opens.ts";

let configured = false;
let purifyConfigured = false;

// XML and custom-element names remain visible prose, including unmatched closers.
const CUSTOM_MARKUP_RE = /^<\/?[a-z][a-z\d]*[-_:][\w:.-]*(?=[\s/>]|$)/iu;

const INVISIBLE_CHAR_RE =
  /[\p{Default_Ignorable_Code_Point}\p{Cf}\p{Cc}\u2800\u2028\u2029]/u;
const EXTENDED_PICTOGRAPHIC_RE = /\p{Extended_Pictographic}/u;
const EMOJI_MODIFIER_RE = /\p{Emoji_Modifier}/u;
const JOINER_SCRIPT_RE =
  /[\p{Script=Arabic}\p{Script=Syriac}\p{Script=Nko}\p{Script=Mandaic}\p{Script=Mongolian}\p{Script=Devanagari}\p{Script=Bengali}\p{Script=Gurmukhi}\p{Script=Gujarati}\p{Script=Oriya}\p{Script=Tamil}\p{Script=Telugu}\p{Script=Kannada}\p{Script=Malayalam}\p{Script=Sinhala}\p{Script=Myanmar}\p{Script=Khmer}\p{Script=Tibetan}\p{Script=Thaana}]/u;

function isEmojiJoinLeft(cps: readonly string[], index: number): boolean {
  if (index < 0) return false;
  const ch = cps[index];
  if (!ch) return false;
  if (EXTENDED_PICTOGRAPHIC_RE.test(ch) || EMOJI_MODIFIER_RE.test(ch)) {
    return true;
  }
  if (ch === "\uFE0F" && index > 0) {
    const prev = cps[index - 1];
    return Boolean(prev && EXTENDED_PICTOGRAPHIC_RE.test(prev));
  }
  return false;
}

function isEmojiJoinRight(cps: readonly string[], index: number): boolean {
  const ch = cps[index];
  return Boolean(ch && EXTENDED_PICTOGRAPHIC_RE.test(ch));
}

/** Replaces invisible/control chars with [U+XXXX], preserving valid script/emoji joiners. */
export function revealInvisibleBlueprintChars(text: string): string {
  if (!INVISIBLE_CHAR_RE.test(text)) return text;
  const cps = Array.from(text);
  let out = "";
  for (let i = 0; i < cps.length; i += 1) {
    const ch = cps[i]!;
    const cp = ch.codePointAt(0);
    if (
      cp === undefined ||
      cp === 0x09 ||
      cp === 0x0a ||
      cp === 0x0d ||
      !INVISIBLE_CHAR_RE.test(ch)
    ) {
      out += ch;
      continue;
    }
    const prev = i > 0 ? cps[i - 1] : undefined;
    const next = i + 1 < cps.length ? cps[i + 1] : undefined;
    if (
      (cp === 0xfe0e || cp === 0xfe0f) &&
      ((prev && EXTENDED_PICTOGRAPHIC_RE.test(prev)) ||
        (prev && /^[0-9#*]$/.test(prev) && next === "\u20E3"))
    ) {
      out += ch;
      continue;
    }
    if (
      (cp === 0x200c || cp === 0x200d) &&
      prev &&
      next &&
      JOINER_SCRIPT_RE.test(prev) &&
      JOINER_SCRIPT_RE.test(next)
    ) {
      out += ch;
      continue;
    }
    if (
      cp === 0x200d &&
      isEmojiJoinLeft(cps, i - 1) &&
      isEmojiJoinRight(cps, i + 1)
    ) {
      out += ch;
      continue;
    }
    out += `[U+${cp.toString(16).toUpperCase().padStart(4, "0")}]`;
  }
  return out;
}

function revealInvisibleTextNodes(fragment: DocumentFragment): void {
  const walker = fragment.ownerDocument.createTreeWalker(fragment, 4);
  for (let node = walker.nextNode(); node; node = walker.nextNode()) {
    const value = node.nodeValue;
    if (!value) continue;
    const revealed = revealInvisibleBlueprintChars(value);
    if (revealed !== value) node.nodeValue = revealed;
  }
}

function exposeHiddenTokenList(tokens: readonly Token[]): Token[] {
  const out: Token[] = [];
  for (const token of tokens) {
    if (token.type === "def") {
      const raw = token.raw.replace(/\r?\n$/, "");
      out.push({
        type: "paragraph",
        raw: token.raw,
        text: raw,
        tokens: [{ type: "html", raw, text: raw, pre: false, block: false }],
      } as Tokens.Paragraph);
      continue;
    }
    if (token.type === "blockquote" && "tokens" in token && token.tokens) {
      out.push({
        ...token,
        tokens: exposeHiddenTokenList(token.tokens),
      });
      continue;
    }
    if (token.type === "list" && "items" in token && token.items) {
      out.push({
        ...token,
        items: token.items.map((item: Tokens.ListItem) => ({
          ...item,
          tokens: exposeHiddenTokenList(item.tokens),
        })),
      });
      continue;
    }
    out.push(token);
  }
  if ("links" in tokens) {
    (out as TokensList).links = (tokens as TokensList).links;
  }
  return out;
}

// Strip source comments in one forward pass so emitted text stays literal.
function stripHtmlComments(text: string): string {
  let cursor = 0;
  let out = "";
  while (cursor < text.length) {
    const start = text.indexOf("<!--", cursor);
    if (start === -1) break;
    const end = text.indexOf("-->", start + 4);
    if (end === -1) break;
    out += text.slice(cursor, start);
    cursor = end + 3;
  }
  return cursor === 0 ? text : out + text.slice(cursor);
}

/** Block fetch-capable markup outside the image policy. */
const SANITIZE_CONFIG = {
  USE_PROFILES: { html: true },
  FORBID_TAGS: [
    "style",
    "video",
    "audio",
    "source",
    "track",
    "object",
    "embed",
    "iframe",
  ],
  FORBID_ATTR: ["style", "srcset", "ping", "formaction"],
};

/** Retain task checkboxes without resource attributes. */
function ensureDOMPurifyConfigured(): void {
  if (purifyConfigured) return;
  DOMPurify.addHook("afterSanitizeAttributes", (node) => {
    if (node.nodeName === "INPUT") {
      node.removeAttribute("src");
      node.removeAttribute("formaction");
    }
  });
  purifyConfigured = true;
}

/** Percent-encode a link href; invalid values are dropped. */
function cleanLinkHref(href: string): string {
  try {
    return encodeURI(href).replace(/%25/g, "%");
  } catch {
    return "";
  }
}

function ensureMarkedConfigured(): void {
  if (configured) return;
  marked.use({
    gfm: true,
    renderer: {
      code({ text, lang, codeBlockStyle }) {
        if (renderHtmlMode === "all") {
          const info = lang?.trim() ?? "";
          const langMatch = /^(\S+)(?:\s+([\s\S]+))?$/.exec(info);
          const langName = langMatch?.[1] ?? "";
          const extraInfo = langMatch?.[2]?.trim() ?? "";
          const classAttr = langName
            ? ` class="language-${escapeHtml(langName)}"`
            : "";
          const trailingNewline = text.endsWith("\n") ? "" : "\n";
          const codeHtml = `<pre><code${classAttr}>${escapeHtml(text)}${trailingNewline}</code></pre>\n`;
          return extraInfo
            ? `<p><code>${escapeHtml(info)}</code></p>\n${codeHtml}`
            : codeHtml;
        }
        if (!linkProjectId || linkUntrusted) return false;
        if (lang?.trim() || codeBlockStyle === "indented") return false;
        return (
          renderProsePathBlock(text, linkProjectId, {
            index: linkCitations,
            navigation: linkNavigation,
          }) ?? false
        );
      },
      link({ raw, href, title, text, tokens }) {
        const labelHtml =
          renderHtmlMode === "all" ? this.parser.parseInline(tokens) : text;
        let rendered: string;
        if (isProjectPathHref(href)) {
          const occurrence = navigationOccurrence(href, "link", linkNavigation);
          const request = !linkUntrusted
            ? renderNavigationRequest(href, labelHtml, occurrence)
            : undefined;
          if (request) {
            rendered = request;
          } else {
            const target =
              linkProjectId && !linkUntrusted
                ? resolveProsePathTarget(href, {
                    index: linkCitations,
                    navigation: occurrence,
                  })
                : undefined;
            rendered = renderMarkdownProjectPathLink(href, labelHtml, {
              projectId: linkProjectId,
              untrusted: linkUntrusted,
              requireValidatedTarget: linkRequiresValidatedProjectPaths,
              target,
            });
          }
        } else {
          // Link fields can close attributes without explicit escaping.
          const cleaned = cleanLinkHref(href);
          // Invalid hrefs render as text.
          if (!cleaned) {
            rendered = labelHtml;
          } else {
            const t = title ? ` data-tip="${escapeHtml(title)}"` : "";
            rendered = `<a href="${escapeHtml(cleaned)}" rel="noopener noreferrer" class="den-external-link"${t}>${labelHtml}</a>`;
          }
        }
        if (renderHtmlMode !== "all") return rendered;
        const meta: string[] = [];
        if (href && (href !== text || !labelHtml)) meta.push(escapeHtml(href));
        if (title && title !== text) meta.push(`&quot;${escapeHtml(title)}&quot;`);
        if (meta.length > 0) {
          return labelHtml
            ? `${rendered} (${meta.join(" ")})`
            : `(${meta.join(" ")})`;
        }
        return labelHtml ? rendered : escapeHtml(raw);
      },
      // Citations take precedence over navigation references.
      codespan({ text }) {
        if (!linkProjectId || linkUntrusted) return false;
        return (
          renderProsePathCodespan(text, linkProjectId, {
            index: linkCitations,
            navigation: linkNavigation,
          }) ?? false
        );
      },
      // Nested text tokens are handled by their inline children.
      text(token) {
        if (!linkProjectId || linkUntrusted) return false;
        if ("tokens" in token && token.tokens) return false;
        if (token.type === "escape") return false;
        if ("escaped" in token && token.escaped) return false;
        return (
          linkifyProsePathsInText(token.text, linkProjectId, {
            index: linkCitations,
            navigation: linkNavigation,
          }) ?? false
        );
      },
      image({ raw, href, title }) {
        if (renderHtmlMode !== "all") return false;
        let out = raw;
        if (href && !out.includes(href)) out += ` (${href})`;
        if (title && !out.includes(title)) out += ` "${title}"`;
        return escapeHtml(out);
      },
      html({ text }) {
        if (renderHtmlMode === "all") return escapeHtml(text);
        if (!renderHtmlMode && !CUSTOM_MARKUP_RE.test(text)) return false;
        return escapeHtml(stripHtmlComments(text));
      },
    },
  });
  configured = true;
}

let linkProjectId: string | undefined;
let linkUntrusted: boolean = false;
let linkCitations: ProseCitationIndex | undefined;
let linkNavigation: ProseNavigationIndex | undefined;
let linkRequiresValidatedProjectPaths = false;
let renderHtmlMode: LiteralHtmlMode = false;

const markdownHtmlCache = new ByteCache<string, string>(8 * 1024 * 1024, 512);

export type LiteralHtmlMode = boolean | "all";

export type RenderMarkdownOptions = {
  inline?: boolean;
  /** Surface destinations on untrusted links. */
  untrusted?: boolean;
  /** Project context for project-path navigation buttons. */
  projectId?: string;
  /** Cited-path index for prose path opens (citation layer). */
  citations?: ProseCitationIndex;
  /** Durable host-validated non-evidentiary project-path targets. */
  navigation?: ProseNavigationIndex;
  /** Require citation or durable host metadata before assistant path links activate. */
  requireValidatedProjectPaths?: boolean;
  /** Render HTML tokens as text (true omits comments; "all" keeps comments). */
  literalHtml?: LiteralHtmlMode;
};

/** Render sanitized Markdown HTML. */
export function renderMarkdownHtml(
  source: string | Token[],
  opts?: RenderMarkdownOptions,
): string {
  const inline = opts?.inline === true;
  const untrusted = opts?.untrusted === true;
  const projectId = opts?.projectId?.trim();
  const citations = opts?.citations;
  const navigation = opts?.navigation;
  const requireValidatedProjectPaths =
    opts?.requireValidatedProjectPaths === true;
  const literalHtml: LiteralHtmlMode =
    opts?.literalHtml === "all" ? "all" : opts?.literalHtml === true;
  const literalKey = literalHtml === "all" ? "a" : literalHtml ? "l" : "-";
  const locationKey = projectId
    ? `${outsideRootId(projectId) ?? ""}:${chatLocationsVersion(projectId)}`
    : "";
  const cacheKey = typeof source === "string"
    ? `${untrusted ? "u" : "t"}${requireValidatedProjectPaths ? "v" : "-"}${literalKey}${inline ? "i" : "b"}\0${projectId ?? ""}\0${locationKey}\0${citations?.key ?? ""}\0${navigation?.key ?? ""}\0${source}`
    : undefined;
  const cached = cacheKey === undefined ? undefined : markdownHtmlCache.get(cacheKey);
  if (cached !== undefined) return cached;

  ensureMarkedConfigured();
  linkProjectId = projectId;
  linkUntrusted = untrusted;
  linkCitations = citations;
  linkNavigation = navigation ? { ...navigation, positions: new Map() } : undefined;
  linkRequiresValidatedProjectPaths = requireValidatedProjectPaths;
  renderHtmlMode = literalHtml;
  // Repeatedly parsing a growing stream can cost quadratic time.
  let html: string;
  try {
    html = measureSync(
      "markdown.render",
      () => {
        const raw =
          literalHtml === "all" && !inline
            ? marked.parser(
                exposeHiddenTokenList(
                  typeof source === "string"
                    ? marked.lexer(source, { gfm: true })
                    : source,
                ),
              )
            : typeof source === "string"
              ? inline
                ? marked.parseInline(source, { async: false })
                : marked.parse(source, { async: false })
              : inline
                ? marked.Parser.parseInline(source)
                : marked.parser(source);
        ensureDOMPurifyConfigured();
        // Transforming nodes before serialization preserves attribute delimiters.
        const fragment = DOMPurify.sanitize(raw, {
          ...SANITIZE_CONFIG,
          RETURN_DOM_FRAGMENT: true,
        });
        if (!fragment) {
          return "";
        }
        // Code and wide tables scroll sideways inside prose instead of widening it.
        for (const pre of fragment.querySelectorAll("pre")) {
          wrapInScrollportFrame(pre as HTMLElement, { frameClass: "markdown-code-scroll", axis: "x", defer: true });
        }
        for (const table of fragment.querySelectorAll("table")) {
          const extent = fragment.ownerDocument.createElement("div");
          table.replaceWith(extent);
          extent.append(table);
          wrapInScrollportFrame(extent, {
            frameClass: "markdown-table-scroll",
            axis: "x",
            defer: true,
            viewportAttributes: { tabindex: "0", role: "region", "aria-label": "Table" },
          });
        }
        transformSanitizedMarkdown(fragment, { untrusted });
        if (literalHtml === "all") {
          revealInvisibleTextNodes(fragment);
        }
        const holder = fragment.ownerDocument.createElement("div");
        holder.append(fragment);
        return holder.innerHTML;
      },
      {
        chars: typeof source === "string"
          ? source.length
          : source.reduce((total, token) => total + token.raw.length, 0),
      },
    );
  } finally {
    linkProjectId = undefined;
    linkUntrusted = false;
    linkCitations = undefined;
    linkNavigation = undefined;
    linkRequiresValidatedProjectPaths = false;
    renderHtmlMode = false;
  }

  if (cacheKey === undefined) return html;
  markdownHtmlCache.set(cacheKey, html, (cacheKey.length + html.length) * 2 + 64);
  return html;
}
