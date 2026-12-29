import { describe, expect, it } from "vitest";
import { classifyMcpHttpUrl, parseMcpHttpUrl } from "./mcp-http-url.ts";

describe("parseMcpHttpUrl", () => {
  it.each([
    ["127.0.0.1:8765", "http://127.0.0.1:8765", "loopback"],
    ["127.0.0.1:8765/mcp", "http://127.0.0.1:8765/mcp", "loopback"],
    ["127.0.0.1:80/mcp?mode=dev", "http://127.0.0.1/mcp?mode=dev", "loopback"],
    ["127.0.0.1:443/mcp", "http://127.0.0.1:443/mcp", "loopback"],
    ["localhost:8765", "http://localhost:8765", "loopback"],
    ["localhost:80/mcp?a=1", "http://localhost/mcp?a=1", "loopback"],
    ["http://127.0.0.1:8765/mcp", "http://127.0.0.1:8765/mcp", "loopback"],
    ["https://127.0.0.1:8765/mcp", "https://127.0.0.1:8765/mcp", "loopback"],
    ["[::1]:8765", "http://[::1]:8765", "loopback"],
    ["[::1]:80/mcp?k=v", "http://[::1]/mcp?k=v", "loopback"],
    ["[::1]:443/mcp", "http://[::1]:443/mcp", "loopback"],
    ["::1", "http://[::1]", "loopback"],
    ["::1/mcp?x=1", "http://[::1]/mcp?x=1", "loopback"],
    ["intel.example/mcp", "https://intel.example/mcp", "remote"],
    ["intel.example:80", "https://intel.example:80", "remote"],
    ["intel.example:80/mcp?token=abc", "https://intel.example:80/mcp?token=abc", "remote"],
    ["intel.example:443/mcp?token=abc", "https://intel.example/mcp?token=abc", "remote"],
    ["intel.example:8443/mcp?token=abc", "https://intel.example:8443/mcp?token=abc", "remote"],
    ["https://intel.example/mcp", "https://intel.example/mcp", "remote"],
    ["https://intel.example:80/mcp?token=abc", "https://intel.example:80/mcp?token=abc", "remote"],
    ["https://intel.example:443/mcp?token=abc", "https://intel.example/mcp?token=abc", "remote"],
    ["https://intel.example:8443/mcp?token=abc", "https://intel.example:8443/mcp?token=abc", "remote"],
    ["http://intel.example/mcp", "http://intel.example/mcp", "remote"],
    ["http://intel.example:80/mcp", "http://intel.example/mcp", "remote"],
    ["172.17.0.2:8080/mcp", "https://172.17.0.2:8080/mcp", "remote"],
    ["172.17.0.2:80/mcp?v=1", "https://172.17.0.2:80/mcp?v=1", "remote"],
    ["[2001:db8::1]:80/mcp?v=1", "https://[2001:db8::1]:80/mcp?v=1", "remote"],
    ["[2001:db8::1]:443/mcp?v=1", "https://[2001:db8::1]/mcp?v=1", "remote"],
    ["[2001:db8::1]:8443/mcp", "https://[2001:db8::1]:8443/mcp", "remote"],
    ["https://[2001:db8::1]:80/mcp?v=1", "https://[2001:db8::1]:80/mcp?v=1", "remote"],
    ["localhost.evil.com/mcp", "https://localhost.evil.com/mcp", "remote"],
    ["localhost.evil.com:80/mcp", "https://localhost.evil.com:80/mcp", "remote"],
    ["host:80/mcp?source=https://x", "https://host:80/mcp?source=https://x", "remote"],
    ["127.0.0.1:8080/mcp?source=https://x", "http://127.0.0.1:8080/mcp?source=https://x", "loopback"],
    ["https://host:80/mcp?source=http://x", "https://host:80/mcp?source=http://x", "remote"],
  ] as const)("%s → %s (%s)", (input, url, kind) => {
    expect(parseMcpHttpUrl(input)).toEqual({ ok: true, url, kind });
  });

  it.each(["", "ftp://intel.example/mcp", "ftp://host:80/mcp?source=https://x", "http://user:pass@127.0.0.1/mcp", "/mcp"])(
    "rejects %s",
    (input) => {
      const got = parseMcpHttpUrl(input);
      expect(got.ok).toBe(false);
    },
  );
});

describe("classifyMcpHttpUrl", () => {
  it("accepts a schemeless loopback address", () => {
    expect(classifyMcpHttpUrl("127.0.0.1:8765", false)).toEqual({
      ok: true,
      url: "http://127.0.0.1:8765",
      kind: "loopback",
    });
  });

  it("refuses explicit remote HTTP", () => {
    expect(classifyMcpHttpUrl("http://intel.example/mcp", false)).toEqual({
      ok: false,
      code: "remote_requires_https",
    });
  });

  it("refuses a remote URL in project scope", () => {
    expect(classifyMcpHttpUrl("https://intel.example/mcp", true)).toEqual({
      ok: false,
      code: "project_remote_forbidden",
    });
  });
});
