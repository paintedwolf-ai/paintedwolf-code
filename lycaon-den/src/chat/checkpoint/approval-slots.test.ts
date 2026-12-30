import { describe, expect, it } from "vitest";
import { approvalOptionFixture } from "./approval-test-fixtures.ts";
import { assignApprovalSlots, optionForAssignedSlot } from "./approval-slots.ts";

describe("approval slots", () => {
  it("assigns each rung its fixed digit once and grouped options none", () => {
    const options = [
      approvalOptionFixture({ id: "once", rung: "once" }),
      approvalOptionFixture({ id: "day", rung: "day", kind: "lease" }),
      approvalOptionFixture({ id: "chat", rung: "chat", kind: "lease" }),
      approvalOptionFixture({ id: "project", rung: "project", kind: "lease" }),
      approvalOptionFixture({ id: "redacted", rung: "redacted", kind: "redacted" }),
      approvalOptionFixture({ id: "grouped-project", rung: "project", kind: "lease", group: "Also allow" }),
      approvalOptionFixture({ id: "grouped-chat", rung: "chat", kind: "lease", group: "Allow and stop asking" }),
    ];
    const slots = assignApprovalSlots(options, "once");
    expect(slots.get("once")).toBe(1);
    expect(slots.get("day")).toBe(2);
    expect(slots.get("chat")).toBe(3);
    expect(slots.get("project")).toBe(4);
    expect(slots.get("redacted")).toBeUndefined();
    expect(slots.get("grouped-project")).toBeUndefined();
    expect(slots.get("grouped-chat")).toBeUndefined();
  });

  it("gives digit 1 only to the recommended option when tracked and unchanged both appear", () => {
    const options = [
      approvalOptionFixture({ id: "track_and_replace", rung: "tracked", kind: "tracked", title: "Protect" }),
      approvalOptionFixture({ id: "send_unchanged", rung: "unchanged", kind: "current_action", title: "Send unchanged" }),
      approvalOptionFixture({ id: "send_redacted", rung: "redacted", kind: "redacted", title: "Send redacted" }),
      approvalOptionFixture({ id: "day", rung: "day", kind: "lease" }),
    ];
    const slots = assignApprovalSlots(options, "track_and_replace");
    expect(slots.get("track_and_replace")).toBe(1);
    expect(slots.get("send_unchanged")).toBeUndefined();
    expect(slots.get("send_redacted")).toBeUndefined();
    expect(slots.get("day")).toBe(2);
    expect(optionForAssignedSlot(options, slots, 1)?.id).toBe("track_and_replace");
    expect(optionForAssignedSlot(options, slots, 2)?.id).toBe("day");

    // When send_unchanged is recommended instead, it keeps 1 and tracked gets none.
    const reversed = assignApprovalSlots(options, "send_unchanged");
    expect(reversed.get("send_unchanged")).toBe(1);
    expect(reversed.get("track_and_replace")).toBeUndefined();
    expect(optionForAssignedSlot(options, reversed, 1)?.id).toBe("send_unchanged");
  });

  it("assigns digit 4 to only one option when project and device are both ungrouped", () => {
    const options = [
      approvalOptionFixture({ id: "path_access_once", rung: "once" }),
      approvalOptionFixture({ id: "path_access_project", rung: "project", kind: "lease" }),
      approvalOptionFixture({ id: "path_access_device", rung: "device", kind: "lease" }),
    ];
    const slots = assignApprovalSlots(options, "path_access_once");
    expect(slots.get("path_access_project")).toBe(4);
    expect(slots.get("path_access_device")).toBeUndefined();
    expect(optionForAssignedSlot(options, slots, 4)?.id).toBe("path_access_project");
  });

  it("picks only the ungrouped, enabled option for a digit", () => {
    const options = [
      approvalOptionFixture({ id: "once", rung: "once" }),
      approvalOptionFixture({ id: "project", rung: "project", kind: "lease", disabled: true, note: "no project" }),
      approvalOptionFixture({ id: "trust", rung: "device", kind: "lease", group: "Trust" }),
      approvalOptionFixture({ id: "chat", rung: "chat", kind: "lease" }),
    ];
    const slots = assignApprovalSlots(options);
    expect(optionForAssignedSlot(options, slots, 1)?.id).toBe("once");
    expect(optionForAssignedSlot(options, slots, 3)?.id).toBe("chat");
    // A disabled rung stays disabled; the grouped device option never answers its digit.
    expect(optionForAssignedSlot(options, slots, 4)).toBeUndefined();
    expect(optionForAssignedSlot(options, slots, 2)).toBeUndefined();
  });
});
