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
    { name: "one port", ports: [{ port: 8765, anyPort: false }] },
    {
      name: "several ports",
      ports: [
        { port: 3000, anyPort: false },
        { port: 8765, anyPort: false },
        { port: 9090, anyPort: false },
      ],
    },
    { name: "any port", ports: [{ port: 0, anyPort: true }] },
  ] as const;

  const durations = ["once", "day", "chat", "project", "device"] as const;

  for (const dir of directions) {
    for (const set of portSets) {
      for (const duration of durations) {
        it(`renders ${dir.name} × ${set.name} × ${duration}`, () => {
          const targets: ApprovalTarget[] = set.ports.map((entry) => ({
            kind: "local_port",
            label: "fallback label",
            details: entry.anyPort
              ? { any_port: true, listen: dir.listen, connect: dir.connect }
              : { port: entry.port, listen: dir.listen, connect: dir.connect },
          }));
          const rendered = targets.map(formatLocalPortTarget);
          expect(rendered).toHaveLength(set.ports.length);
          for (let i = 0; i < set.ports.length; i++) {
            const entry = set.ports[i]!;
            const wantPort = entry.anyPort ? "Any local port" : `Port ${entry.port}`;
            expect(rendered[i]).toBe(`${wantPort} · ${dir.label}`);
          }
        });
      }
    }
  }

  it("refuses invalid structured details and falls back to target.label", () => {
    for (const details of [
      { port: 0, listen: true },
      { any_port: true, port: 8765, listen: true },
      { port: 70000, connect: true },
      { port: 8765, listen: false, connect: false },
    ]) {
      expect(
        formatLocalPortTarget({
          kind: "local_port",
          label: "invalid target",
          details,
        }),
      ).toBe("invalid target");
    }
  });

  it("falls back to target.label when structured details are absent", () => {
    expect(formatLocalPortTarget({ kind: "local_port", label: "Port 4000 · listen" })).toBe(
      "Port 4000 · listen",
    );
  });
});
