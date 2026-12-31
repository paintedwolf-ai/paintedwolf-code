import { describe, expect, it } from "vitest";
import {
  activityCandidate,
  activityHeadline,
  detectCompositeHeadline,
  HYSTERESIS_MARGIN,
  omitIndexWarmingFromTranscript,
} from "./activity-span-model.ts";
import { TOOL_ACTIVITY_PRESENTATION } from "./tool-presentation.generated.ts";
import type { ToolPartView } from "./tool-part-model.ts";
import type { RawTranscriptItem } from "../transcript/projection/transcript-item-model.ts";

function part(
  id: string,
  tool: string,
  title: string,
  options?: Partial<ToolPartView>,
): ToolPartView {
  return {
    id,
    toolCallId: id,
    assistantMessageId: "assistant-1",
    messageId: `result-${id}`,
    tool,
    kind: "generic",
    status: "completed",
    title,
    args: {},
    output: "ok",
    error: null,
    ...options,
  };
}

function tool(partView: ToolPartView): RawTranscriptItem {
  return { kind: "tool", key: partView.id, part: partView };
}

type ActivityItem = Extract<RawTranscriptItem, { kind: "tool" | "index_warming" | "turn_load" }>;

function spanOf(items: readonly RawTranscriptItem[]) {
  const candidates = (items as readonly ActivityItem[]).map((item) => activityCandidate(item));
  return { label: activityHeadline(candidates), entries: candidates.map((candidate) => candidate.entry) };
}

describe("weighted activity headlines", () => {
  it("lets consequential work headline supporting investigation", () => {
    const span = spanOf([
      tool(part("r1", "read", "a.go")),
      tool(part("r2", "read", "b.go")),
      tool(part("r3", "grep", "TODO")),
      tool(part("w1", "edit", "a.go", { kind: "write" })),
    ]);
    expect(span.label).toBe("editing files");
  });

  it("changes the headline when accumulated work overtakes the incumbent", () => {
    const items = [
      tool(part("w1", "edit", "a.go", { kind: "write" })),
      tool(part("v1", "verify", "unit")),
    ];
    expect(spanOf(items).label).toBe("editing files");

    items.push(tool(part("v2", "verify", "integration")));
    expect(spanOf(items).label).toBe("checking work");
  });

  it("holds same-tier incumbent below hysteresis margin and promotes at threshold", () => {
    const incumbent = tool(part("r1", "read", "a.go"));
    const items: RawTranscriptItem[] = [incumbent];
    const incumbentLabel = spanOf(items).label;
    const challengerLabel = spanOf([tool(part("g0", "grep", "needle"))]).label;
    expect(challengerLabel).not.toBe(incumbentLabel);

    // Below threshold: incumbent (1) vs challenger (HYSTERESIS_MARGIN = 3) -> 3 < 1 + 3.
    for (let i = 1; i <= HYSTERESIS_MARGIN; i++) {
      items.push(tool(part(`g${i}`, "grep", `match-${i}`)));
    }
    expect(spanOf(items).label).toBe(incumbentLabel);

    // At threshold: incumbent (1) vs challenger (1 + HYSTERESIS_MARGIN = 4) -> promotes.
    items.push(tool(part("g-threshold", "grep", "match-threshold")));
    expect(spanOf(items).label).toBe(challengerLabel);
  });

  it("keeps the incumbent headline on a tie", () => {
    const span = spanOf([
      tool(part("w1", "edit", "a.go", { kind: "write" })),
      tool(part("v1", "verify", "unit")),
    ]);
    expect(span.label).toBe("editing files");
  });

  it("does not let incidental bookkeeping rename substantive work", () => {
    const span = spanOf([
      tool(part("r1", "read", "a.go")),
      tool(part("u1", "update_progress", "step one")),
      tool(part("u2", "handoff_release", "paths")),
    ]);
    expect(span.label).toBe("reading files");
  });

  it("uses the first authored headline when every vote is incidental", () => {
    const span = spanOf([
      tool(part("u1", "update_progress", "step one")),
      tool(part("s1", "handoff_release", "paths")),
    ]);
    expect(span.label).toBe("coordinating");
  });

  it("uses an uncatalogued tool name as an open-world supporting vote", () => {
    const span = spanOf([
      tool(part("m1", "acme__query_tickets", "first")),
      tool(part("m2", "acme__query_tickets", "second")),
    ]);
    expect(span.label).toBe("acme__query_tickets");
  });
});

describe("index warming activity", () => {
  const warming: RawTranscriptItem = {
    kind: "index_warming",
    key: "warm-1",
    workflowRunId: "web-1",
    meta: { trigger: "declared_url", tier: "crawl", topic: "docs.example" },
  };

  it("projects a singleton host row through the same activity surface", () => {
    const span = spanOf([warming]);
    expect(span.label).toBe("researching");
    expect(span.entries[0]?.kind).toBe("index_warming");
  });

  it("joins web tools in the same workflow run", () => {
    const span = spanOf([
      warming,
      tool(
        part("web-1", "web_search", "widgets", {
          workflowRunId: "web-1",
        }),
      ),
    ]);
    expect(span.label).toBe("researching");
    expect(span.entries).toHaveLength(2);
  });

  it("can be removed before activity projection", () => {
    const omitted = omitIndexWarmingFromTranscript([
      warming,
      tool(
        part("web-1", "web_search", "widgets", {
          workflowRunId: "web-1",
        }),
      ),
    ]);
    expect(omitted).toHaveLength(1);
    expect(omitted[0]?.kind).toBe("tool");
  });
});

describe("application testing and title stability", () => {
  it("differentiates local loopback endpoints from external services", () => {
    const authored = TOOL_ACTIVITY_PRESENTATION.http_request!;
    const verifyItem = tool(part("v-pair", "verify", "unit"));
    const verifyHeadline = spanOf([verifyItem]).label;

    const localHostItem = tool(part("h1", "http_request", "http://localhost:3000/api/auth/signin", {
      args: { url: "http://localhost:3000/api/auth/signin" },
    }));
    const localIpItem = tool(part("h-ip", "http_request", "http://127.0.0.1:8080/health", {
      args: { url: "http://127.0.0.1:8080/health" },
    }));
    const localLoopbackSubnetItem = tool(part("h-ip-subnet", "http_request", "http://127.2.3.255:8080/health", {
      args: { url: "http://127.2.3.255:8080/health" },
    }));
    const externalItem = tool(part("h2", "http_request", "https://api.github.com/repos", {
      args: { url: "https://api.github.com/repos" },
    }));
    const dnsPrefixItem = tool(part("h-dns", "http_request", "https://127.example.org/health", {
      args: { url: "https://127.example.org/health" },
    }));
    const networkNameItem = tool(part("h-mdns", "http_request", "http://printer.local/status", {
      args: { url: "http://printer.local/status" },
    }));

    // Local loopback targets specialize away from the authored external endpoint headline.
    const localHostCand = activityCandidate(localHostItem as ActivityItem);
    const localIpCand = activityCandidate(localIpItem as ActivityItem);
    const localLoopbackSubnetCand = activityCandidate(localLoopbackSubnetItem as ActivityItem);
    expect(localHostCand.role).toBe(authored.role);
    expect(localHostCand.headline).not.toBe(authored.headline);
    expect(localIpCand.headline).toBe(localHostCand.headline);
    expect(localLoopbackSubnetCand.headline).toBe(localHostCand.headline);

    // Real external and 127.example.org DNS targets retain their authored role and headline.
    const externalCand = activityCandidate(externalItem as ActivityItem);
    const dnsPrefixCand = activityCandidate(dnsPrefixItem as ActivityItem);
    expect(externalCand.role).toBe(authored.role);
    expect(externalCand.headline).toBe(authored.headline);
    expect(dnsPrefixCand.role).toBe(authored.role);
    expect(dnsPrefixCand.headline).toBe(authored.headline);
    // A .local name is another computer on the network, not this one.
    expect(activityCandidate(networkNameItem as ActivityItem).headline).toBe(authored.headline);
    expect(spanOf([externalItem]).label).toBe(authored.headline);
    expect(spanOf([dnsPrefixItem]).label).toBe(authored.headline);

    // Varying only the target URL determines whether pairing with verify promotes to composite.
    const verifyCand = activityCandidate(verifyItem as ActivityItem);
    const localComposite = detectCompositeHeadline([localHostCand, verifyCand]);
    expect(localComposite).not.toBeNull();
    expect(localComposite).not.toBe(localHostCand.headline);
    expect(localComposite).not.toBe(verifyHeadline);
    expect(localComposite).not.toBe(authored.headline);
    expect(detectCompositeHeadline([localIpCand, verifyCand])).toBe(localComposite);
    expect(detectCompositeHeadline([localLoopbackSubnetCand, verifyCand])).toBe(localComposite);
    expect(spanOf([localHostItem, verifyItem]).label).toBe(localComposite);
    expect(spanOf([localIpItem, verifyItem]).label).toBe(localComposite);
    expect(spanOf([localLoopbackSubnetItem, verifyItem]).label).toBe(localComposite);

    expect(detectCompositeHeadline([externalCand, verifyCand])).toBeNull();
    expect(detectCompositeHeadline([dnsPrefixCand, verifyCand])).toBeNull();
    expect(spanOf([externalItem, verifyItem]).label).toBe(verifyHeadline);
    expect(spanOf([dnsPrefixItem, verifyItem]).label).toBe(verifyHeadline);

    // Non-special scheme 127/8 stays local while same-scheme DNS and external targets stay external.
    const nonSpecialLocalItem = tool(part("h-grpc-local", "http_request", "grpc://127.0.0.2:50051/health", {
      args: { url: "grpc://127.0.0.2:50051/health" },
    }));
    const nonSpecialDnsItem = tool(part("h-grpc-dns", "http_request", "grpc://127.example.org:50051/health", {
      args: { url: "grpc://127.example.org:50051/health" },
    }));
    const nonSpecialExternalItem = tool(part("h-grpc-ext", "http_request", "grpc://api.example.org:50051/health", {
      args: { url: "grpc://api.example.org:50051/health" },
    }));
    expect(activityCandidate(nonSpecialLocalItem as ActivityItem).headline).toBe(localHostCand.headline);
    expect(activityCandidate(nonSpecialDnsItem as ActivityItem).headline).toBe(authored.headline);
    expect(activityCandidate(nonSpecialExternalItem as ActivityItem).headline).toBe(authored.headline);
  });

  it("synthesizes 'testing the application' for composite testing clusters", () => {
    const span = spanOf([
      tool(part("c1", "command", "curl http://localhost:3000/signin")),
      tool(part("p1", "page_open", "http://localhost:3000/signin", {
        args: { url: "http://localhost:3000/signin" },
      })),
      tool(part("p2", "page_snapshot", "Sign-in page")),
      tool(part("p3", "page_act", "click SSO")),
      tool(part("h1", "http_request", "http://localhost:8081/realms/focus", {
        args: { url: "http://localhost:8081/realms/focus/protocol/openid-connect/auth" },
      })),
      tool(part("c2", "command", "curl http://localhost:3000/todos")),
      tool(part("v1", "view_image", "screenshot.png")),
    ]);

    expect(span.label).toBe("testing the application");
  });

  it("maintains title stability and prevents flip-flopping across a testing stream", () => {
    const items: RawTranscriptItem[] = [
      tool(part("h1", "http_request", "http://localhost:3000/signin", {
        args: { url: "http://localhost:3000/signin" },
      })),
    ];
    expect(spanOf(items).label).toBe("testing endpoints");

    // Supporting command cannot downgrade tier 2 endpoint testing.
    items.push(tool(part("c1", "command", "curl http://localhost:3000/api/auth/signin")));
    expect(spanOf(items).label).toBe("testing endpoints");

    // Adding interface driving promotes to composite tier 4 application testing.
    items.push(tool(part("p1", "page_open", "http://localhost:3000/signin", {
      args: { url: "http://localhost:3000/signin" },
    })));
    expect(spanOf(items).label).toBe("testing the application");

    items.push(tool(part("p2", "page_snapshot", "sign in")));
    items.push(tool(part("p3", "page_act", "submit")));
    items.push(tool(part("h2", "http_request", "http://localhost:8081/auth", {
      args: { url: "http://localhost:8081/auth" },
    })));
    expect(spanOf(items).label).toBe("testing the application");

    // Subsequent mechanical commands cannot downgrade composite tier 4.
    for (let i = 2; i <= 9; i++) {
      items.push(tool(part(`c${i}`, "command", `curl test step ${i}`)));
    }
    expect(spanOf(items).label).toBe("testing the application");
  });
});
