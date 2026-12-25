import { render, screen } from "@solidjs/testing-library";
import { describe, expect, it } from "vitest";
import { FindingUnreadNote } from "./FindingUnreadNote.tsx";

describe("FindingUnreadNote", () => {
  it("names what was left out, and says nothing about a finding that was checked", () => {
    const { unmount } = render(() => <FindingUnreadNote unread={{ path: "src/key.ts", reason: "unreadable" }} />);
    expect(screen.getByTestId("finding-unread").textContent).toContain("src/key.ts");
    unmount();
    render(() => <FindingUnreadNote unread={undefined} />);
    expect(screen.queryByTestId("finding-unread")).toBeNull();
  });
});
