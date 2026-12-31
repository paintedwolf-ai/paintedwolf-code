import { mkdirSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { expect, test } from "@playwright/test";
import {
  activateProject,
  apiConfig,
  apiFindHarnessProject,
  liveChatStage,
  openNewChatSession,
  waitHarnessConnected,
  webE2e,
} from "./helpers.ts";

type HarnessPathSubject = {
  requested?: string;
  path: string;
  access: "read" | "write";
  folder?: boolean;
  exact?: boolean;
  create?: string[];
};

const DEPTH_2 = "/a/b";
const DEPTH_40 = "/" + Array.from({ length: 40 }, (_, i) => `dir${String(i).padStart(2, "0")}`).join("/");

type MatrixRow = {
  id: string;
  command: string;
  subjects: HarnessPathSubject[];
  widenClicks?: number;
  openMenu?: boolean;
  reuseCeiling?: string;
  chooseOptionId?: string;
};

function canonicalPathSegments(canonical: string): string[] {
  const trimmed = canonical.trim();
  if (!trimmed || trimmed === "/") return ["/"];
  return ["/", ...trimmed.replace(/^\/+/, "").split("/").filter(Boolean)];
}

function canonicalPathAtRung(canonical: string, rung: number): string {
  const segments = canonicalPathSegments(canonical);
  const pickIndex = Math.max(0, segments.length - 1 - rung);
  return pickIndex <= 0 ? "/" : "/" + segments.slice(1, pickIndex + 1).join("/");
}

const RENDER_MATRIX: MatrixRow[] = [
  {
    id: "01-write-file-rung0-chat",
    command: "> /harness/pw-ua/notes.txt",
    subjects: [{ path: "/harness/pw-ua/notes.txt", access: "write", folder: false }],
  },
  {
    id: "02-write-file-requested-differs-rung0-chat",
    command: "> /harness/pw-ua/notes.txt",
    subjects: [
      {
        path: "/harness/private/pw-ua/notes.txt",
        requested: "/harness/pw-ua/notes.txt",
        access: "write",
        folder: false,
      },
    ],
  },
  {
    id: "03-write-file-rung1-day",
    command: "> /harness/pw-ua/notes.txt",
    subjects: [{ path: "/harness/pw-ua/notes.txt", access: "write", folder: false }],
    widenClicks: 1,
    openMenu: true,
    chooseOptionId: "path_access_day",
  },
  {
    id: "04-write-file-rung2-once",
    command: "> /harness/pw-ua/notes.txt",
    subjects: [{ path: "/harness/pw-ua/notes.txt", access: "write", folder: false }],
    widenClicks: 2,
    reuseCeiling: "none",
    chooseOptionId: "path_access_once",
  },
  {
    id: "05-write-folder-create-rung0-chat",
    command: "mkdir -p /harness/pw-ua/out",
    subjects: [
      {
        path: "/harness/pw-ua/out",
        access: "write",
        folder: true,
        create: ["/harness/pw-ua/out"],
      },
    ],
  },
  {
    id: "06-write-file-create-parents-rung0-chat",
    command: "echo ok > /harness/pw-ua/a/b/f.txt",
    subjects: [
      {
        path: "/harness/pw-ua/a/b/f.txt",
        access: "write",
        folder: false,
        create: ["/harness/pw-ua/a", "/harness/pw-ua/a/b", "/harness/pw-ua/a/b/f.txt"],
      },
    ],
  },
  {
    id: "07-write-file-exact-rung0-chat",
    command: "ssh-keygen -f ~/.ssh/id_ed25519",
    subjects: [
      {
        path: "/harness/home/.ssh/id_ed25519",
        requested: "~/.ssh/id_ed25519",
        access: "write",
        folder: false,
        exact: true,
      },
    ],
    chooseOptionId: "path_access_chat",
  },
  {
    id: "08-write-folder-exact-rung0-chat",
    command: "chmod 700 /harness/home/.ssh",
    subjects: [
      {
        path: "/harness/home/.ssh",
        access: "write",
        folder: true,
        exact: true,
      },
    ],
  },
  {
    id: "09-read-file-rung0-chat",
    command: "cat /harness/home/.ssh/id_ed25519",
    subjects: [
      {
        path: "/harness/home/.ssh/id_ed25519",
        access: "read",
        folder: false,
        exact: true,
      },
    ],
  },
  {
    id: "10-read-file-rung1-project",
    command: "cat /harness/pw-ua/secret.conf",
    subjects: [{ path: "/harness/pw-ua/secret.conf", access: "read", folder: false }],
    widenClicks: 1,
    openMenu: true,
    chooseOptionId: "path_access_project",
  },
  {
    id: "11-read-folder-rung0-device",
    command: "ls /harness/pw-ua/secrets",
    subjects: [{ path: "/harness/pw-ua/secrets", access: "read", folder: true }],
    openMenu: true,
    chooseOptionId: "path_access_device",
  },
  {
    id: "12-multi-subject-read-write",
    command: "cp /harness/pw-ua/in.cfg /harness/pw-ua/out.cfg",
    subjects: [
      { path: "/harness/pw-ua/out.cfg", access: "write", folder: false },
      { path: "/harness/pw-ua/in.cfg", access: "read", folder: false },
    ],
    chooseOptionId: "path_access_chat",
  },
];

webE2e.describe("path access card layout and render matrix", () => {
  webE2e(
    "card height stays bounded between depth 2 and depth 40 at 380px and 1280px",
    async ({ page, request }, testInfo) => {
      test.setTimeout(240_000);
      const screenshotDir = process.env.UA05_SCREENSHOT_DIR?.trim();
      if (screenshotDir) {
        mkdirSync(screenshotDir, { recursive: true });
      }
      const savePng = async (
        locator: ReturnType<typeof page.locator>,
        filename: string,
      ) => {
        const outPath = testInfo.outputPath(filename);
        await locator.screenshot({ path: outPath });
        if (screenshotDir) {
          await locator.screenshot({ path: join(screenshotDir, filename) });
        }
      };

      await page.setViewportSize({ width: 1280, height: 900 });
      await page.goto("/");
      await waitHarnessConnected(page);
      const project = await apiFindHarnessProject(request);
      const { apiUrl, token } = apiConfig();
      const auth = { Authorization: `Bearer ${token}` };
      await activateProject(page, project.id);

      const heights: Record<string, { cardHeight: number; ladderHeight: number }> = {};

      const injectAndMeasure = async (
        label: string,
        width: number,
        subjects: HarnessPathSubject[],
        command: string,
      ) => {
        // Keep desktop width while clicking sidebar new-chat-btn, then resize to target width.
        await page.setViewportSize({ width: 1280, height: 900 });
        const sessionId = await openNewChatSession(page);
        const inject = await request.post(`${apiUrl}/harness/checkpoints/tool_approval`, {
          headers: { ...auth, "Content-Type": "application/json" },
          data: {
            session_id: sessionId,
            command,
            path_subjects: subjects,
          },
        });
        expect(inject.ok(), await inject.text()).toBeTruthy();

        if (width !== 1280) {
          await page.setViewportSize({ width, height: 900 });
        }

        const stage = liveChatStage(page);
        const card = stage.getByTestId("tool-approval-card");
        await expect(card).toBeVisible({ timeout: 30_000 });
        const ladder = card.getByTestId("approval-path-ladder-0");
        await expect(ladder).toBeVisible();
        await page.evaluate(
          () => new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))),
        );

        const cardBox = await card.boundingBox();
        const ladderBox = await ladder.boundingBox();
        expect(cardBox).not.toBeNull();
        expect(ladderBox).not.toBeNull();
        const cardHeight = Math.round((cardBox?.height ?? 0) * 10) / 10;
        const ladderHeight = Math.round((ladderBox?.height ?? 0) * 10) / 10;
        heights[label] = { cardHeight, ladderHeight };
        await savePng(card, `${label}.png`);
        return { cardHeight, ladderHeight, card };
      };

      const expectChosenInView = async (
        card: ReturnType<typeof page.locator>,
        context: string,
      ) => {
        const ladder = card.getByTestId("approval-path-ladder-0");
        const chosen = ladder.locator("button[aria-pressed='true']");
        await expect(chosen, `${context}: chosen segment visible`).toBeVisible();
        await expect
          .poll(
            async () => {
              const ladderBox = await ladder.boundingBox();
              const chosenBox = await chosen.boundingBox();
              if (!ladderBox || !chosenBox) return false;
              return (
                chosenBox.y >= ladderBox.y - 1 &&
                chosenBox.y + chosenBox.height <= ladderBox.y + ladderBox.height + 1
              );
            },
            { timeout: 5_000, message: `${context}: chosen segment within ladder bounds` },
          )
          .toBe(true);
      };

      const h2_380 = await injectAndMeasure(
        "depth2-380px",
        380,
        [{ path: DEPTH_2, access: "write", folder: false }],
        `> ${DEPTH_2}`,
      );
      const h40_380 = await injectAndMeasure(
        "depth40-380px",
        380,
        [{ path: DEPTH_40, access: "write", folder: false }],
        `> ${DEPTH_40}`,
      );
      const chosenButton = (card: ReturnType<typeof page.locator>) =>
        card.getByTestId("approval-path-ladder-0").locator("button[aria-pressed='true']");
      const chosenRung = async (card: ReturnType<typeof page.locator>) =>
        chosenButton(card).getAttribute("data-rung");
      await expectChosenInView(h40_380.card, "depth40-380px mount/resize");
      const initialRung = Number(await chosenRung(h40_380.card));
      expect(initialRung).toBe(0);
      await expect(chosenButton(h40_380.card)).toHaveAttribute("aria-label", DEPTH_40);
      for (let i = 0; i < 15; i++) {
        await h40_380.card.getByTestId("approval-path-wider-0").click();
      }
      await expectChosenInView(h40_380.card, "depth40-380px after Wider");
      const widenedRung = Number(await chosenRung(h40_380.card));
      expect(widenedRung).toBe(15);
      await expect(chosenButton(h40_380.card)).toHaveAttribute("aria-label", canonicalPathAtRung(DEPTH_40, 15));
      for (let i = 0; i < 15; i++) {
        await h40_380.card.getByTestId("approval-path-narrower-0").click();
      }
      await expectChosenInView(h40_380.card, "depth40-380px after Narrower");
      expect(Number(await chosenRung(h40_380.card))).toBe(initialRung);
      await expect(chosenButton(h40_380.card)).toHaveAttribute("aria-label", DEPTH_40);

      const h2_1280 = await injectAndMeasure(
        "depth2-1280px",
        1280,
        [{ path: DEPTH_2, access: "write", folder: false }],
        `> ${DEPTH_2}`,
      );
      const h40_1280 = await injectAndMeasure(
        "depth40-1280px",
        1280,
        [{ path: DEPTH_40, access: "write", folder: false }],
        `> ${DEPTH_40}`,
      );
      await expectChosenInView(h40_1280.card, "depth40-1280px mount");
      await page.setViewportSize({ width: 380, height: 900 });
      await expectChosenInView(h40_1280.card, "depth40 resized 1280->380");
      await page.setViewportSize({ width: 1280, height: 900 });
      await expectChosenInView(h40_1280.card, "depth40 resized 380->1280");
      for (let i = 0; i < 15; i++) {
        await h40_1280.card.getByTestId("approval-path-wider-0").click();
      }
      await expectChosenInView(h40_1280.card, "depth40-1280px after Wider");
      expect(Number(await chosenRung(h40_1280.card))).toBe(15);
      await expect(chosenButton(h40_1280.card)).toHaveAttribute("aria-label", canonicalPathAtRung(DEPTH_40, 15));
      for (let i = 0; i < 15; i++) {
        await h40_1280.card.getByTestId("approval-path-narrower-0").click();
      }
      await expectChosenInView(h40_1280.card, "depth40-1280px after Narrower");
      expect(Number(await chosenRung(h40_1280.card))).toBe(0);
      await expect(chosenButton(h40_1280.card)).toHaveAttribute("aria-label", DEPTH_40);

      console.log(`UA05_HEIGHTS_JSON=${JSON.stringify(heights)}`);
      writeFileSync(testInfo.outputPath("heights.json"), JSON.stringify(heights, null, 2));
      if (screenshotDir) {
        writeFileSync(join(screenshotDir, "heights.json"), JSON.stringify(heights, null, 2));
      }

      // Real browser layout check: depth 40 vs depth 2 differs by at most the 3-line path box limit.
      expect(Math.abs(h40_380.cardHeight - h2_380.cardHeight)).toBeLessThanOrEqual(84);
      expect(Math.abs(h40_1280.cardHeight - h2_1280.cardHeight)).toBeLessThanOrEqual(84);
      expect(h40_380.ladderHeight).toBeLessThanOrEqual(90);
      expect(h40_1280.ladderHeight).toBeLessThanOrEqual(90);

      for (const row of RENDER_MATRIX) {
        await page.setViewportSize({ width: 1280, height: 900 });
        const sessionId = await openNewChatSession(page);
        const inject = await request.post(`${apiUrl}/harness/checkpoints/tool_approval`, {
          headers: { ...auth, "Content-Type": "application/json" },
          data: {
            session_id: sessionId,
            command: row.command,
            path_subjects: row.subjects,
            reuse_ceiling: row.reuseCeiling ?? "",
          },
        });
        expect(inject.ok(), await inject.text()).toBeTruthy();
        const injected = (await inject.json()) as { checkpoint_id: string };

        const stage = liveChatStage(page);
        const card = stage.getByTestId("tool-approval-card");
        await expect(card).toBeVisible({ timeout: 30_000 });

        for (let i = 0; i < (row.widenClicks ?? 0); i++) {
          await card.getByTestId("approval-path-wider-0").click();
        }

        const expectedRungs: number[] = [];
        await expect(card.locator("[data-testid^='approval-path-subject-']")).toHaveCount(row.subjects.length);
        for (let idx = 0; idx < row.subjects.length; idx++) {
          const subject = row.subjects[idx]!;
          const expectedRung = idx === 0 ? (subject.exact ? 0 : (row.widenClicks ?? 0)) : 0;
          expectedRungs.push(expectedRung);
          const segments = canonicalPathSegments(subject.path);
          const expectedPath = canonicalPathAtRung(subject.path, expectedRung);

          const subjectRow = card.getByTestId(`approval-path-subject-${idx}`);
          if (row.subjects.length > 1) {
            await expect(subjectRow.locator(".den-approval-path-access")).toHaveText(
              subject.access === "read" ? "Read" : "Write",
            );
          } else {
            await expect(subjectRow.locator(".den-approval-path-access")).toHaveCount(0);
          }

          if (subject.requested && subject.requested !== subject.path) {
            await expect(card.getByTestId(`approval-path-requested-${idx}`)).toContainText(subject.requested);
          } else {
            await expect(card.getByTestId(`approval-path-requested-${idx}`)).toHaveCount(0);
          }

          const ladder = card.getByTestId(`approval-path-ladder-${idx}`);
          const chosen = ladder.locator("button[aria-pressed='true']");
          await expect(chosen).toHaveCount(1);
          await expect(chosen).toHaveAttribute("data-rung", String(expectedRung));
          await expect(chosen).toHaveAttribute("aria-label", expectedPath);

          if (subject.exact) {
            await expect(card.getByTestId(`approval-path-wider-${idx}`)).toHaveCount(0);
            await expect(card.getByTestId(`approval-path-narrower-${idx}`)).toHaveCount(0);
            await expect(card.getByTestId(`approval-path-exact-note-${idx}`)).toBeVisible();
            for (let seg = 0; seg < segments.length - 1; seg++) {
              await expect(ladder.locator(`button[data-seg="${seg}"]`)).toBeDisabled();
            }
            await expect(ladder.locator(`button[data-seg="${segments.length - 1}"]`)).toBeEnabled();
          } else {
            await expect(card.getByTestId(`approval-path-exact-note-${idx}`)).toHaveCount(0);
            await expect(card.getByTestId(`approval-path-wider-${idx}`)).toBeVisible();
            await expect(card.getByTestId(`approval-path-narrower-${idx}`)).toBeVisible();
            if (segments.length > 1) {
              await expect(ladder.locator(`button[data-seg="${segments.length - 2}"]`)).toBeEnabled();
            }
          }
        }

        const primary = card.getByTestId("approval-approve-primary");
        await expect(primary).toBeEnabled();

        if (row.openMenu) {
          await card.getByTestId("approval-grant-face").click();
          const menu = page.getByTestId("approval-grant-menu");
          await expect(menu).toBeVisible();
          for (const offerId of [
            "path_access_once",
            "path_access_day",
            "path_access_project",
            "path_access_device",
          ]) {
            await expect(menu.locator(`[data-offer-id="${offerId}"]`)).toBeEnabled();
          }
          await savePng(stage, `${row.id}.png`);
        } else {
          await savePng(card, `${row.id}.png`);
          if (row.reuseCeiling === "none") {
            await card.getByTestId("approval-grant-face").click();
            const menu = page.getByTestId("approval-grant-menu");
            await expect(menu).toBeVisible();
            for (const offerId of [
              "path_access_day",
              "path_access_chat",
              "path_access_project",
              "path_access_device",
            ]) {
              await expect(menu.locator(`[data-offer-id="${offerId}"]`)).toBeDisabled();
            }
            await page.keyboard.press("Escape");
            await expect(menu).toHaveCount(0);
          }
        }

        if (row.chooseOptionId) {
          const resolvePath = `/v1/sessions/${sessionId}/checkpoints/${injected.checkpoint_id}`;
          const resolvedResponse = page.waitForResponse(
            (response) =>
              response.request().method() === "POST" &&
              new URL(response.url()).pathname === resolvePath,
            { timeout: 15_000 },
          );
          if (row.openMenu) {
            await page
              .getByTestId("approval-grant-menu")
              .locator(`[data-offer-id="${row.chooseOptionId}"]`)
              .click();
          } else {
            await primary.click();
          }
          const response = await resolvedResponse;
          expect(response.ok(), await response.text()).toBeTruthy();
          expect(response.request().postDataJSON()).toMatchObject({
            kind: "tool_approval",
            action: "approve",
            option_id: row.chooseOptionId,
            path_rungs: expectedRungs,
          });
        }
      }
    },
  );
});
