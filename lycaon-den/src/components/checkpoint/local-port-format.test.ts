import { describe, expect, it } from "vitest";
import { formatLocalPortTarget } from "./local-port-format.ts";
import type { ApprovalTarget } from "../../api/types.ts";

describe("local_port render matrix (I10)", () => {
  const directions = [
    { name: "listen", listen: true, connect: false, label: "listen" },
    { name: "connect", listen: false, connect: true, label: "connect" },
    { name: "both", listen: true, connect: true, label: "listen and connect" },
  ] as const;

  const portSets = [
    { name: "one port", ports: [8765] },
    { name: "several ports", ports: [3000, 8765, 9090] },
    { name: "any port", ports: [0] },
  ] as const;

  const durations = ["once", "day", "chat", "project", "device"] as const;

  for (const dir of directions) {
    for (const set of portSets) {
      for (const duration of durations) {
        it(`renders ${dir.name} × ${set.name} × ${duration}`, () => {
          const targets: ApprovalTarget[] = set.ports.map((port) => ({
            kind: "local_port",
            label: port > 0 ? `Port ${port} · ${dir.label}` : `Any local port · ${dir.label}`,
            details: { port, listen: dir.listen, connect: dir.connect },
          }));
          const rendered = targets.map(formatLocalPortTarget);
          expect(rendered).toHaveLength(set.ports.length);
          for (let i = 0; i < set.ports.length; i++) {
            const port = set.ports[i]!;
            const wantPort = port > 0 ? `Port ${port}` : "Any local port";
            expect(rendered[i]).toBe(`${wantPort} · ${dir.label}`);
          }
        });
      }
    }
  }

  it("falls back to target.label when structured details are absent", () => {
    expect(formatLocalPortTarget({ kind: "local_port", label: "Port 4000 · listen" })).toBe(
      "Port 4000 · listen",
    );
  });
});
