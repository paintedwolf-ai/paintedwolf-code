import { afterEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { SearchResultGroup } from "./SearchResultGroup.tsx";

afterEach(() => {
  document.body.replaceChildren();
});

describe("SearchResultGroup symbol refresh continuation", () => {
  it("renders a continue action when symbol search retries have stopped", () => {
    const onContinue = vi.fn();
    render(() => (
      <SearchResultGroup
        groups={[]}
        selectedHitKey={null}
        issueNote="Results may be incomplete. Symbol search stopped after automatic retries."
        onContinueSymbolSearch={onContinue}
        gridTemplate="120px 1fr 160px 80px"
        onSelectHit={() => {}}
        onPivot={() => {}}
        onNavigate={() => {}}
      />
    ));

    const note = screen.getByTestId("search-issue-note");
    expect(note.textContent).toContain("stopped");
    const button = screen.getByTestId("search-symbol-continue");
    fireEvent.click(button);
    expect(onContinue).toHaveBeenCalledTimes(1);
  });
});
