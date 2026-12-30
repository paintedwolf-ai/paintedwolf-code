import { expect, type APIRequestContext, type Page } from "@playwright/test";
import {
  apiSeedSessionTranscript,
  bootstrapChatSession,
  liveChatStage,
  transcriptMessages,
  webE2e,
} from "./helpers.ts";

async function installCitationMessages(
  request: APIRequestContext,
  sessionId: string,
  assistantContent: string,
) {
  await apiSeedSessionTranscript(
    request,
    sessionId,
    transcriptMessages([
      {
        id: crypto.randomUUID(),
        role: "user",
        content: "Show me the main file",
        created_at: "2026-07-23T20:00:00Z",
        seq: 1,
        ord: 1,
      },
      {
        id: crypto.randomUUID(),
        role: "assistant",
        content: assistantContent,
        status: "complete",
        created_at: "2026-07-23T20:00:01Z",
        seq: 2,
        ord: 2,
        grounding: {
          traced: true,
          cited_evidence: [
            {
              handle: "read#1",
              path: "cmd/fixture/main.go",
              line: 9,
              excerpt: "func main()",
              verdict: "matched",
            },
          ],
        },
      },
    ]),
  );
}

/** Open a chat, then append grounded rows through the harness's real store path. */
async function openMockedChat(
  page: Page,
  request: Parameters<typeof bootstrapChatSession>[1],
  assistantContent: string,
) {
  await bootstrapChatSession(page, request);
  const sessionId = (
    (await liveChatStage(page).getByTestId("chat-stream").getAttribute("data-session-id")) ??
    ""
  ).trim();
  expect(sessionId).toBeTruthy();
  await installCitationMessages(request ?? page.request, sessionId, assistantContent);
}

/** Citation path click opens the Files stage editor; external editor launch needs the desktop app. */
webE2e.describe("citation source opens in-app", () => {
  webE2e(
    "path click in citation panel opens the Files stage editor",
    async ({ page, request }) => {
      await openMockedChat(page, request, "I found the relevant code.");

      // Geometry is measured once the row has landed in the transcript, not while it is still arriving.
      const chicklet = page.locator(".den-chat-transcript-visual").getByTestId("citation-evidence-chicklet");
      await expect(chicklet).toBeVisible({ timeout: 30_000 });
      const summary = chicklet.locator(".den-transcript-disclosure-header");
      const geometry = await chicklet.evaluate((element) => {
        const header = element.querySelector(".den-transcript-disclosure-header")!;
        return {
          width: element.getBoundingClientRect().width,
          headerWidth: header.getBoundingClientRect().width,
          headerHeight: header.getBoundingClientRect().height,
        };
      });
      // At rest the whole link is the hit target, to its last pixel.
      expect(geometry.headerWidth).toBeCloseTo(geometry.width, 0);
      await summary.click({
        position: { x: geometry.headerWidth - 2, y: geometry.headerHeight / 2 },
      });

      const panel = page.getByTestId("citation-evidence-chicklet-panel");
      await expect(panel).toBeVisible();
      await expect.poll(() => chicklet.evaluate((element) => {
        const stream = element.closest(".den-chat-transcript-visual")!;
        return Math.abs(element.getBoundingClientRect().width - stream.getBoundingClientRect().width);
      })).toBeLessThan(1);
      const link = panel.getByTestId("source-path-link");
      await expect(link).toHaveText("cmd/fixture/main.go:9");
      await link.click();

      await expect(page.getByTestId("project-files-view")).toBeVisible({
        timeout: 15_000,
      });
      await expect(page.getByTestId("files-editor-crumb")).toContainText(
        "main.go",
      );
      await expect(page.getByTestId("files-editor-host")).toContainText(
        "func main()",
      );
    },
  );

  webE2e(
    "prose citation mention links and opens the Files stage editor (D-PROSE-EVIDENCE-LINK)",
    async ({ page, request }) => {
      await openMockedChat(
        page,
        request,
        "The entrypoint lives in `cmd/fixture/main.go` — nothing else registers.",
      );

      const button = page.locator(".assistant-prose .den-source-path-link");
      await expect(button).toBeVisible({ timeout: 30_000 });
      await expect(button).toHaveText("cmd/fixture/main.go");
      await expect(button).toHaveAttribute("data-den-source-path", "cmd/fixture/main.go");
      // No line in the prose — the cited line is the jump target.
      await expect(button).toHaveAttribute("data-den-source-line", "9");
      await button.click();

      await expect(page.getByTestId("project-files-view")).toBeVisible({
        timeout: 15_000,
      });
      await expect(page.getByTestId("files-editor-crumb")).toContainText(
        "main.go",
      );
      await expect(page.getByTestId("files-editor-host")).toContainText(
        "func main()",
      );
    },
  );

  webE2e(
    "prose path:start-end mention carries end line into the Files open",
    async ({ page, request }) => {
      await openMockedChat(
        page,
        request,
        "See the block in `cmd/fixture/main.go:9-13` for the entrypoint.",
      );

      const button = page.locator(".assistant-prose .den-source-path-link");
      await expect(button).toBeVisible({ timeout: 30_000 });
      await expect(button).toHaveAttribute("data-den-source-path", "cmd/fixture/main.go");
      await expect(button).toHaveAttribute("data-den-source-line", "9");
      await expect(button).toHaveAttribute("data-den-source-end-line", "13");
      await button.click();

      await expect(page.getByTestId("project-files-view")).toBeVisible({
        timeout: 15_000,
      });
      await expect(page.getByTestId("files-pane-presentation")).toHaveAttribute(
        "data-pending",
        "false",
        { timeout: 15_000 },
      );
      await expect(page.getByTestId("files-editor-crumb")).toContainText("main.go");
      await expect(page.getByTestId("files-editor-host")).toContainText(
        "func main()",
      );
      // Verify the editor selected the full cited line range (9-13), from line 9's first character through line 13's last character.
      await expect.poll(async () => {
        return page.getByTestId("files-editor-host").locator(".cm-content").evaluate((el) => {
          type CmLine = { number: number; from: number; to: number };
          type CmState = {
            doc: {
              lines: number;
              line(n: number): CmLine;
              lineAt(pos: number): CmLine;
              sliceString(from: number, to: number): string;
            };
            selection: { main: { from: number; to: number; empty: boolean } };
          };
          const node = el as unknown as {
            cmTile?: { root?: { view?: { state?: CmState } } };
            cmView?: { view?: { state?: CmState } };
          };
          const view = node.cmTile?.root?.view ?? node.cmView?.view;
          if (!view?.state || view.state.doc.lines < 13) return null;
          const { from, to, empty } = view.state.selection.main;
          const start = view.state.doc.line(9);
          const end = view.state.doc.line(13);
          return {
            startLine: view.state.doc.lineAt(from).number,
            endLine: view.state.doc.lineAt(to).number,
            fromMatchesLineStart: from === start.from,
            toMatchesLineEnd: to === end.to,
            selectedText: view.state.doc.sliceString(from, to),
            empty,
          };
        });
      }, { timeout: 15_000 }).toEqual({
        startLine: 9,
        endLine: 13,
        fromMatchesLineStart: true,
        toMatchesLineEnd: true,
        selectedText: "func main() {\n\tif err := app.Run(); err != nil {\n\t\tlog.Fatal(err)\n\t}\n}",
        empty: false,
      });
    },
  );
});
