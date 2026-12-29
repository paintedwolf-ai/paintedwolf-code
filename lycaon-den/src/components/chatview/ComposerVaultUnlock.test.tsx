import { createSignal, flush } from "solid-js";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ChatVault } from "../../api/types.ts";
import { applyChatVault, chatVault } from "../../chat/vault/chat-vault-store.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { resetSurfaceQueriesForTests } from "../../ui/surface-query.ts";
import { createComposerVaultUnlock, VaultUnlockButton } from "./ComposerVaultUnlock.tsx";

const CHAT = "11111111-1111-4111-8111-111111111111";
const OTHER_CHAT = "22222222-2222-4222-8222-222222222222";

function unlocked(sessionId = CHAT): ChatVault {
  const now = Date.now();
  return {
    chat_session_id: sessionId, unlocked: true, unlocked_at: new Date(now).toISOString(),
    closes_at: new Date(now + 15 * 60_000).toISOString(), expires_at: new Date(now + 4 * 3_600_000).toISOString(),
  };
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((res) => { resolve = res; });
  return { promise, resolve };
}

function setup(get: () => Promise<ChatVault>) {
  const getChatVault = vi.fn(get);
  const lockChatVault = vi.fn(async () => ({ chat_session_id: CHAT, unlocked: false }));
  const client = stubClient({ getChatVault, lockChatVault });
  render(() => {
    const state = createComposerVaultUnlock({
      client: () => client, connected: () => true, sessionId: () => CHAT, revision: () => "r",
    });
    return <VaultUnlockButton state={state} />;
  });
  return { getChatVault, lockChatVault };
}

afterEach(() => {
  cleanup();
  resetSurfaceQueriesForTests();
  applyChatVault({ chat_session_id: CHAT, unlocked: false });
  applyChatVault({ chat_session_id: OTHER_CHAT, unlocked: false });
});

describe("composer vault unlock", () => {
  it("shows an unlocked chat and locks it on request", async () => {
    const h = setup(async () => unlocked());
    const button = await screen.findByTestId("composer-vault-unlock");
    fireEvent.click(button);
    expect(h.lockChatVault).toHaveBeenCalledWith(CHAT);
    await waitFor(() => expect(screen.queryByTestId("composer-vault-unlock")).toBeNull());
  });

  it("follows the engine's events after the first read", async () => {
    setup(async () => ({ chat_session_id: CHAT, unlocked: false }));
    await waitFor(() => expect(screen.queryByTestId("composer-vault-unlock")).toBeNull());
    applyChatVault(unlocked());
    await screen.findByTestId("composer-vault-unlock");
    applyChatVault({ chat_session_id: CHAT, unlocked: false });
    await waitFor(() => expect(screen.queryByTestId("composer-vault-unlock")).toBeNull());
  });

  it("ignores a stale locked initial read after a live unlock event arrives mid-flight", async () => {
    const initialRead = deferred<ChatVault>();
    const { getChatVault } = setup(() => initialRead.promise);
    await waitFor(() => expect(getChatVault).toHaveBeenCalledTimes(1));

    applyChatVault(unlocked());
    await screen.findByTestId("composer-vault-unlock");

    initialRead.resolve({ chat_session_id: CHAT, unlocked: false });
    await Promise.resolve();
    await Promise.resolve();

    expect(screen.queryByTestId("composer-vault-unlock")).not.toBeNull();
    expect(chatVault(CHAT)?.unlocked).toBe(true);
  });

  it("ignores a stale unlocked initial read after a live lock event arrives mid-flight", async () => {
    applyChatVault(unlocked());
    const initialRead = deferred<ChatVault>();
    const { getChatVault } = setup(() => initialRead.promise);
    await screen.findByTestId("composer-vault-unlock");
    await waitFor(() => expect(getChatVault).toHaveBeenCalledTimes(1));

    applyChatVault({ chat_session_id: CHAT, unlocked: false });
    await waitFor(() => expect(screen.queryByTestId("composer-vault-unlock")).toBeNull());

    initialRead.resolve(unlocked());
    await Promise.resolve();
    await Promise.resolve();

    expect(screen.queryByTestId("composer-vault-unlock")).toBeNull();
    expect(chatVault(CHAT)?.unlocked).toBe(false);
  });

  it("keeps another session's vault events isolated from the active session's initial read", async () => {
    const initialRead = deferred<ChatVault>();
    const { getChatVault } = setup(() => initialRead.promise);
    await waitFor(() => expect(getChatVault).toHaveBeenCalledTimes(1));

    // Event for a different session must not cancel CHAT's in-flight read.
    applyChatVault(unlocked(OTHER_CHAT));
    initialRead.resolve(unlocked(CHAT));

    await screen.findByTestId("composer-vault-unlock");
    expect(chatVault(CHAT)?.unlocked).toBe(true);
  });

  it("applies a later legitimate refresh after an earlier live event superseded the initial read", async () => {
    const firstRead = deferred<ChatVault>();
    const secondRead = deferred<ChatVault>();
    const getChatVault = vi.fn<() => Promise<ChatVault>>()
      .mockReturnValueOnce(firstRead.promise)
      .mockReturnValueOnce(secondRead.promise);
    const client = stubClient({ getChatVault, lockChatVault: vi.fn() });
    const [revision, setRevision] = createSignal("r1");

    render(() => {
      const state = createComposerVaultUnlock({
        client: () => client, connected: () => true, sessionId: () => CHAT, revision,
      });
      return <VaultUnlockButton state={state} />;
    });
    await waitFor(() => expect(getChatVault).toHaveBeenCalledTimes(1));

    // Live unlock supersedes stale first read.
    applyChatVault(unlocked());
    await screen.findByTestId("composer-vault-unlock");
    firstRead.resolve({ chat_session_id: CHAT, unlocked: false });
    await Promise.resolve();
    expect(screen.queryByTestId("composer-vault-unlock")).not.toBeNull();

    // Later legitimate refresh (new revision) updates state cleanly.
    flush(() => setRevision("r2"));
    await waitFor(() => expect(getChatVault).toHaveBeenCalledTimes(2));
    secondRead.resolve({ chat_session_id: CHAT, unlocked: false });
    await waitFor(() => expect(screen.queryByTestId("composer-vault-unlock")).toBeNull());
  });

  it("does not apply a delayed initial read after teardown", async () => {
    const initialRead = deferred<ChatVault>();
    const client = stubClient({ getChatVault: vi.fn(() => initialRead.promise), lockChatVault: vi.fn() });
    const view = render(() => {
      const state = createComposerVaultUnlock({
        client: () => client, connected: () => true, sessionId: () => CHAT, revision: () => "r",
      });
      return <VaultUnlockButton state={state} />;
    });

    view.unmount();
    initialRead.resolve(unlocked());
    await Promise.resolve();
    await Promise.resolve();

    expect(chatVault(CHAT)?.unlocked).toBe(false);
  });
});
