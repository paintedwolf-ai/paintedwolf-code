import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { WhatsNewDialog } from "./WhatsNewDialog.tsx";
import { REPOSITORY_URL } from "../../../shared/brand.ts";

const { writeClipboardText, openAppLink, confirmAndOpenExternalLink } = vi.hoisted(() => ({
  confirmAndOpenExternalLink: vi.fn(async (_href: string) => true),
  writeClipboardText: vi.fn(async (_text: string) => undefined),
  openAppLink: vi.fn(async (_href: string) => true),
}));

vi.mock("../../utils/clipboard.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../utils/clipboard.ts")>()),
  writeClipboardText,
}));

vi.mock("../../platform/desktop/external-link.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../platform/desktop/external-link.ts")>()),
  openAppLink,
  confirmAndOpenExternalLink,
}));

describe("WhatsNewDialog", () => {
  it("opens first-party note links directly and confirms third-party destinations", async () => {
    openAppLink.mockClear();
    confirmAndOpenExternalLink.mockClear();
    render(() => <WhatsNewDialog open version="1.0.1" notes={`[Release](${REPOSITORY_URL}/releases/tag/v1.0.1) [Other](https://example.com)`} onClose={() => {}} onGotIt={() => {}} />);
    fireEvent.click(screen.getByRole("link", { name: /Release/ }));
    fireEvent.click(screen.getByRole("link", { name: /Other/ }));
    expect(openAppLink).toHaveBeenCalledWith(`${REPOSITORY_URL}/releases/tag/v1.0.1`);
    expect(confirmAndOpenExternalLink).toHaveBeenCalledWith("https://example.com");
  });

  it("renders the full release notes and lets the reader acknowledge them", () => {
    const onClose = vi.fn();
    const onGotIt = vi.fn();
    render(() => (
      <WhatsNewDialog
        open
        version="0.2.0"
        notes="### Changed\n\n- Prepared the next pre-1.0 release."
        onClose={onClose}
        onGotIt={onGotIt}
      />
    ));

    expect(screen.getByTestId("whats-new-dialog").textContent).toMatch(
      /What’s new in 0\.2\.0/,
    );
    expect(screen.getByTestId("whats-new-dialog-notes").textContent).toMatch(
      /Prepared the next pre-1\.0 release/,
    );

    fireEvent.click(screen.getByTestId("whats-new-dialog-got-it"));
    expect(onGotIt).toHaveBeenCalledTimes(1);
  });

  it("closes from the close control, backdrop, or Escape without acknowledging", () => {
    const onClose = vi.fn();
    const onGotIt = vi.fn();
    render(() => (
      <WhatsNewDialog
        open
        version="0.2.0"
        notes="### Changed"
        onClose={onClose}
        onGotIt={onGotIt}
      />
    ));

    fireEvent.click(screen.getByTestId("whats-new-dialog-close"));
    fireEvent.click(screen.getByTestId("whats-new-dialog-backdrop"));
    fireEvent.keyDown(screen.getByTestId("whats-new-dialog"), { key: "Escape" });

    expect(onClose).toHaveBeenCalledTimes(3);
    expect(onGotIt).not.toHaveBeenCalled();
  });

  it("keeps every close path disabled while acknowledging the release", () => {
    const onClose = vi.fn();
    render(() => (
      <WhatsNewDialog
        open
        busy
        version="0.2.0"
        notes="### Changed"
        onClose={onClose}
        onGotIt={() => undefined}
      />
    ));

    fireEvent.click(screen.getByTestId("whats-new-dialog-close"));
    fireEvent.click(screen.getByTestId("whats-new-dialog-backdrop"));
    fireEvent.keyDown(screen.getByTestId("whats-new-dialog"), { key: "Escape" });

    expect(onClose).not.toHaveBeenCalled();
  });

  it("copies the website page for this release", async () => {
    writeClipboardText.mockClear();
    openAppLink.mockClear();
    let resolveCopy!: () => void;
    writeClipboardText.mockImplementationOnce(
      () => new Promise<undefined>((resolve) => { resolveCopy = () => resolve(undefined); }),
    );
    const { unmount } = render(() => (
      <WhatsNewDialog
        open
        version="v1.2.0"
        notes="### Added"
        onClose={() => undefined}
        onGotIt={() => undefined}
      />
    ));

    const copyButton = screen.getByTestId("whats-new-dialog-copy-link");
    expect(copyButton.textContent).toBe("Copy release link");

    fireEvent.click(copyButton);
    expect(writeClipboardText).toHaveBeenCalledWith("https://paintedwolf.ai/releases/1.2.0/");
    expect(copyButton.textContent).toBe("Copy release link");

    resolveCopy();
    await waitFor(() => {
      expect(copyButton.textContent).toBe("Link copied");
    });

    fireEvent.click(screen.getByTestId("whats-new-dialog-star"));
    expect(openAppLink).toHaveBeenCalledWith(REPOSITORY_URL);
    unmount();

    // A rejected clipboard write never claims the link was copied.
    writeClipboardText.mockRejectedValueOnce(new Error("clipboard denied"));
    render(() => (
      <WhatsNewDialog
        open
        version="v1.2.0"
        notes="### Added"
        onClose={() => undefined}
        onGotIt={() => undefined}
      />
    ));
    const retryCopy = screen.getByTestId("whats-new-dialog-copy-link");
    fireEvent.click(retryCopy);
    await Promise.resolve();
    await Promise.resolve();
    flush();
    expect(retryCopy.textContent).toBe("Copy release link");
  });
});
