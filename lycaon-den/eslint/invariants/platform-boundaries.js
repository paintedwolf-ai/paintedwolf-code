import { API_OPERATIONS } from "../../src/api/operations.generated.ts";

const SRC = "src/**/*.{ts,tsx}";

// POST operations that only read, check, test, or preview without mutating host state.
const READ_ONLY_POST_OPERATIONS = new Set([
  "checkMcpProviders",
  "checkScanners",
  "importDetectionPack",
  "previewHistoryRetention",
  "refreshHostResources",
  "refreshProviderModels",
  "resolveSocketGrant",
  "testProvider",
  "testWebResearchProvider",
]);

const SETTINGS_WRITE_OPERATIONS = Object.entries(API_OPERATIONS)
  .filter(([name, op]) => op.method !== "GET" && !READ_ONLY_POST_OPERATIONS.has(name))
  .map(([name]) => name)
  .sort()
  .join("|");

/** Native bridges, persistence and navigation each have one module that reaches them. */
export default [
  {
    name: "no-native-confirm-sheet",
    message: "Confirm through platform/interaction/confirm-dialog.ts; Den opens no native dialog sheet.",
    files: [SRC],
    tests: true,
    imports: [{ from: "@tauri-apps/plugin-dialog" }],
    seed: { file: "src/platform/interaction/confirm-dialog.ts", code: `export const sheet = () => import("@tauri-apps/plugin-dialog");` },
  },
  {
    name: "no-shell-plugin",
    message: "Den spawns nothing through the shell plugin; open paths and URLs through the platform navigation modules.",
    files: [SRC],
    tests: true,
    imports: [{ from: "@tauri-apps/plugin-shell" }],
    seed: { file: "src/platform/desktop/external-link.ts", code: `import { open } from "@tauri-apps/plugin-shell"; export { open };` },
  },
  {
    name: "host-events-go-through-the-window-channel",
    message: "Emit and listen through platform/windows/window-channel.ts.",
    files: [SRC],
    ignores: ["src/platform/windows/window-channel.ts"],
    imports: [{ from: "@tauri-apps/api/event" }],
    seed: { file: "src/platform/windows/item-windows.ts", code: `import { listen } from "@tauri-apps/api/event"; export { listen };` },
  },
  {
    name: "drop-bridge-stays-in-platform",
    message: "Read native drops through platform/files; feature code does not import the webview bridge.",
    files: ["src/{chat,components,workflow}/**/*.{ts,tsx}"],
    imports: [{ from: "@tauri-apps/api/webview" }],
    seed: { file: "src/chat/composer/add-to-chat.ts", code: `export const bridge = () => import("@tauri-apps/api/webview");` },
  },
  {
    name: "no-platform-spawn-commands-in-chrome",
    message: "Platform open and reveal commands belong to platform modules and the native shell, not UI code.",
    files: ["src/{components,files,settings}/**/*.{ts,tsx}"],
    syntax: [
      "Literal[value=/open -R|\\/select,|xdg-open|explorer.exe|cmd \\/c/]",
      "TemplateElement[value.raw=/open -R|\\/select,|xdg-open|explorer.exe|cmd \\/c/]",
    ],
    seed: { file: "src/components/tool/ToolPartCard.tsx", code: `export const reveal = ["xdg-open", "."];` },
  },
  {
    name: "clipboard-goes-through-the-bridge",
    message: "Use utils/clipboard.ts; it falls back to the native clipboard where the web one is unavailable.",
    files: [SRC],
    ignores: ["src/utils/clipboard.ts"],
    syntax: ["MemberExpression[property.name='clipboard']", "MemberExpression[property.value='clipboard']"],
    seed: { file: "src/components/tool/ToolPartCard.tsx", code: `export const copy = (text: string) => navigator.clipboard.writeText(text);` },
  },
  {
    name: "composition-is-read-through-the-helper",
    message: "Read input-method composition from a key event with isImeComposition.",
    files: [SRC],
    ignores: ["src/platform/interaction/ime-composition.ts"],
    syntax: [
      "BinaryExpression[left.property.name='keyCode'][right.value=229]",
      "BinaryExpression[right.property.name='keyCode'][left.value=229]",
    ],
    seed: { file: "src/shortcuts/dispatcher.ts", code: `export const composing = (event: KeyboardEvent) => event.keyCode === 229;` },
  },
  {
    name: "composition-flag-is-read-through-the-helper",
    message: "Read input-method composition from a key event with isImeComposition.",
    files: [SRC],
    // A beforeinput InputEvent is not a key event.
    ignores: ["src/platform/interaction/ime-composition.ts", "src/components/search/SearchQueryBar.tsx"],
    syntax: ["MemberExpression[property.name='isComposing']"],
    seed: { file: "src/shortcuts/dispatcher.ts", code: `export const composing = (event: KeyboardEvent) => event.isComposing;` },
  },
  {
    name: "focus-trap-stays-behind-the-modal-module",
    message: "Trap focus and claim the overlay scope through platform/interaction/modal-focus-trap.ts.",
    files: [SRC],
    ignores: ["src/platform/interaction/modal-focus-trap.ts"],
    imports: [
      { from: "src/platform/interaction/focus-trap.ts", names: ["activateFocusTrap"] },
      { from: "src/shortcuts/dispatcher.ts", names: ["claimOverlayScope"] },
    ],
    seed: {
      file: "src/components/shell/RecentChatSwitcher.tsx",
      code: `import { activateFocusTrap } from "../../platform/interaction/focus-trap.ts"; export { activateFocusTrap };`,
    },
    cases: [
      {
        file: "src/components/shell/RecentChatSwitcher.tsx",
        code: `import { activateFocusTrap } from "../../platform/interaction/focus-trap"; export { activateFocusTrap };`,
        errors: 1,
      },
      {
        file: "src/platform/interaction/modal-focus-trap.ts",
        code: `import { activateFocusTrap } from "./focus-trap"; export { activateFocusTrap };`,
        errors: 0,
      },
    ],
  },
  {
    name: "text-scale-has-one-setter",
    message: "Apply the text scale through platform/desktop/accessibility-text-size.ts.",
    files: [SRC],
    ignores: ["src/platform/desktop/accessibility-text-size.ts"],
    syntax: ["CallExpression[callee.property.name='setProperty'][arguments.0.value='--den-text-scale']"],
    seed: {
      file: "src/platform/harness/harness-driver.ts",
      code: `export const scale = () => document.documentElement.style.setProperty("--den-text-scale", "2");`,
    },
  },
  {
    name: "readiness-comes-from-the-preflight-store",
    message: "Read readiness from the shared preflight store.",
    files: [SRC],
    ignores: ["src/platform/persistence/preflight-store.ts", "src/api/**"],
    syntax: ["CallExpression[callee.property.name='getPreflight']"],
    seed: {
      file: "src/components/home/PreflightNudge.tsx",
      code: `export const load = (client: { getPreflight(): Promise<unknown> }) => client.getPreflight();`,
    },
  },
  {
    name: "app-state-carries-no-token",
    message: "The API token is handed over at connection time and never enters app state.",
    files: ["shared/app-state-types.ts"],
    syntax: ["Identifier[name=/api_?token/i]"],
    seed: { code: `export type Leak = { apiToken: string };` },
  },
  {
    name: "backend-persists-no-token",
    message: "The connection is held in memory; the backend module writes it to no store.",
    files: ["src/platform/connection/backend.ts"],
    syntax: ["MemberExpression[object.name='localStorage']", "Literal[value='write_app_state']"],
    seed: { code: `export const keep = (token: string) => localStorage.setItem("token", token);` },
  },
  {
    name: "app-state-carries-no-worktree",
    message: "App state carries no worktree key; the server holds each chat's worktree.",
    files: ["shared/app-state-types.ts", "src/platform/persistence/app-state-parse.ts"],
    syntax: ["Identifier[name=/worktree/i]", "Literal[value=/worktree/i]", "TemplateElement[value.raw=/worktree/i]"],
    seed: { file: "shared/app-state-types.ts", code: `export type Leak = { worktreeId: string };` },
  },
  {
    name: "unsent-text-stays-off-wire-paths",
    message: "Drafts and prompt recall hold unsent text; wire and transcript code does not read them.",
    files: ["src/{api,chat/session,chat/transcript}/**/*.{ts,tsx}"],
    imports: [{ from: "src/**/composer-drafts.ts" }, { from: "src/**/prompt-recall.ts" }],
    seed: {
      file: "src/chat/transcript/projection/transcript-items.ts",
      code: `import * as recall from "../../composer/prompt-recall.ts"; export { recall };`,
    },
  },
  {
    name: "recall-ring-is-not-persisted",
    message: "The prompt recall ring lives in memory only.",
    files: ["src/chat/composer/prompt-recall.ts"],
    syntax: ["Identifier[name=/^(localStorage|sessionStorage)$/]"],
    imports: [{ from: "src/store/app-state-snapshot.ts" }, { from: "src/store/app-state-background-write.ts" }],
    seed: { code: `export const keep = (ring: string[]) => localStorage.setItem("recall", ring.join());` },
  },
  {
    name: "root-resolution-stays-in-navigation-adapters",
    message: "Resolve a path to a project root only in the audited navigation and attachment adapters.",
    files: [SRC],
    ignores: [
      "src/api/project-path.ts",
      "src/chat/markdown/markdown-project-path-link.ts",
      "src/chat/composer/search-add-to-chat.ts",
      "src/chat/composer/add-to-chat.ts",
      "src/platform/navigation/open-files-surface.ts",
      "src/platform/navigation/open-source.ts",
      "src/components/source/SourcePathLink.tsx",
      "src/components/scan/fix-findings-with-agent.ts",
      "src/components/search/SearchHitDetail.tsx",
    ],
    imports: [{ from: "src/api/project-path.ts", names: ["resolveProjectFile"] }],
    seed: {
      file: "src/components/transcript/UserBubble.tsx",
      code: `import { resolveProjectFile } from "../../api/project-path.ts"; export { resolveProjectFile };`,
    },
  },
  {
    name: "source-navigation-opens-in-den",
    message: "open-source.ts opens in Den; explicit external destinations go through open-local-path.ts.",
    files: ["src/platform/navigation/open-source.ts"],
    imports: [
      { from: "src/**/external-source.ts", names: ["openInExternalEditor"] },
      { from: "src/**/external-open-prefs.ts", names: ["externalOpenPrefs"] },
    ],
    seed: { code: `import { openInExternalEditor } from "./external-source.ts"; export { openInExternalEditor };` },
  },
  {
    name: "path-link-density-is-closed",
    message: "SourcePathLink takes no class; density is a closed variant set.",
    files: ["src/components/source/SourcePathLink.tsx"],
    syntax: ["TSPropertySignature[key.name='class']"],
    seed: { code: `export type Props = { path: string; class?: string };` },
  },
  {
    name: "inline-edit-writes-through-review",
    message: "Inline edits and selection verbs propose hunks; only hunk review writes source.",
    files: ["src/components/source/{inline-edit,verbs}/**/*.{ts,tsx}"],
    ignores: ["src/components/source/inline-edit/HunkReviewPanel.tsx"],
    syntax: ["CallExpression[callee.property.name='replaceProjectSource']", "CallExpression[callee.name='replaceProjectSource']"],
    seed: {
      file: "src/components/source/verbs/selection-verbs.ts",
      code: `export const write = (client: { replaceProjectSource(text: string): void }, text: string) => client.replaceProjectSource(text);`,
    },
  },
  {
    name: "review-live-opens-no-wire",
    message: "Live review rows consume the existing source stream; they call no HTTP client.",
    files: ["src/files/review/review-live.ts"],
    imports: [{ from: "src/api/client*" }],
    seed: { code: `import * as client from "../../api/client.ts"; export { client };` },
  },
  {
    name: "source-events-move-no-editor",
    message: "Source event fan-in records landings; it never opens, reveals or moves the Files editor.",
    files: ["src/files/source/source-events.ts"],
    syntax: [
      "Identifier[name=/^(openFilesBuffer|setFilesStagePaneMode|openReviewLens|emphasizeAndScrollToLine|revealLine|loadBuffer|enterFollow|noteFollowActivity)$/]",
    ],
    seed: { code: `export const openFilesBuffer = () => undefined;` },
  },
  {
    name: "notice-copy-comes-from-the-catalog",
    message: "Notice copy is generated from the host catalog by ./task codegen:client-notices; hand-written modules declare none.",
    files: ["src/notices/**/*.ts"],
    ignores: ["src/notices/client-notices.generated.ts"],
    // Two wire fallbacks carry their own title.
    syntax: [
      "Property[key.name='title'] > Literal[value!=/^(Could not complete request|The last action did not complete, and there is no more detail for this one\\.)$/]",
      "Property[key.name='title'] > TemplateLiteral",
    ],
    seed: { file: "src/notices/client-notices.ts", code: `export const notice = { title: "Something went wrong" };` },
  },
  {
    name: "client-notices-declares-no-copy",
    message: "client-notices.ts reads the generated catalog; it declares no copy and re-exports nothing from it.",
    files: ["src/notices/client-notices.ts"],
    syntax: [
      "Property[key.name=/^(title|message|suggestedAction)$/]",
      "ExportAllDeclaration",
      "ExportNamedDeclaration[source]",
    ],
    seed: { code: `export * from "./client-notices.generated.ts";` },
  },
  {
    name: "approval-card-raises-no-notification",
    message: "High-risk emphasis stays inside the approval card; it reaches no notice, nudge or attention module.",
    files: ["src/components/checkpoint/ApprovalCard.tsx"],
    imports: [{ from: "src/notifications/**" }, { from: "src/notices/**" }, { from: "src/attention/**" }],
    seed: { code: `import * as attention from "../../attention/attention-model.ts"; export { attention };` },
  },
  {
    name: "settings-writes-use-shared-helper",
    message: "Start settings writes through createSettingsWriter or runSettingsWrite instead of hand-rolling mount/visibility guards.",
    files: ["src/components/settings/**/*.{ts,tsx}"],
    ignores: [
      "src/components/settings/settings-write-error.ts",
      "src/components/settings/SettingsStagePanel.tsx",
    ],
    imports: [
      {
        from: "src/components/settings/settings-write-error.ts",
        names: ["createMountedGuard", "useSettingsErrorVisible"],
      },
    ],
    seed: {
      file: "src/components/settings/security/DeviceTrustPanel.tsx",
      code: `import { createMountedGuard } from "../settings-write-error.ts"; export { createMountedGuard };`,
    },
  },
  {
    name: "settings-client-writes-go-through-writer",
    message: "Run settings client writes inside createSettingsWriter / runSettingsWrite (`write:` callback) so connection, project, reload, and unmount outcomes are handled consistently.",
    files: ["src/components/settings/**/*.{ts,tsx}"],
    ignores: ["src/components/settings/settings-write-error.ts"],
    syntax: [
      `CallExpression[callee.property.name=/^(${SETTINGS_WRITE_OPERATIONS})$/]:not(Property[key.name='write'] *)`,
      "CallExpression[callee.property.name='importDetectionPack']:not(Property[key.name='write'] *):not(:has(Property[key.name='dry_run'][value.value=true]))",
    ],
    seed: {
      file: "src/components/settings/security/DeviceTrustPanel.tsx",
      code: `export const save = (client: { updateTrustSettings(body: unknown): Promise<unknown> }) => client.updateTrustSettings({});`,
    },
    cases: [
      {
        file: "src/components/settings/security/DeviceTrustPanel.tsx",
        code: `export const save = (writer: { run(spec: unknown): Promise<unknown> }, client: { updateTrustSettings(body: unknown): Promise<unknown> }) => writer.run({ setting: "Device trust", write: () => client.updateTrustSettings({}) });`,
        errors: 0,
      },
      {
        file: "src/components/settings/security/DetectionPackImportDialog.tsx",
        code: `export const commit = (client: { importDetectionPack(body: unknown): Promise<unknown> }) => client.importDetectionPack({ path: "/pack", dry_run: false });`,
        errors: 1,
      },
      {
        file: "src/components/settings/security/DetectionPackImportDialog.tsx",
        code: `export const preview = (client: { importDetectionPack(body: unknown): Promise<unknown> }) => client.importDetectionPack({ path: "/pack", dry_run: true });`,
        errors: 0,
      },
    ],
  },
];
