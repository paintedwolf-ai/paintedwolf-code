import { createEffect, untrack, type Accessor } from "solid-js";
import type { ChatTabChromeValue } from "../../chat/composer/chat-tab-chrome.tsx";
import { refreshWorkflowState } from "../../chat/workflow/workflow-actions.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import type { AppStore } from "../../store/app-state-model.ts";

export type ChatTabsStateDeps = {
  chrome: ChatTabChromeValue;
  appStore: AppStore;
  sessionId: Accessor<string>;
  projectId: Accessor<string>;
  offline: Accessor<boolean>;
};

export type ChatTabsState = {
  workflowsOpen: Accessor<boolean>;
  setWorkflowsOpen: (open: boolean) => void;
};

export function createChatTabsState(deps: ChatTabsStateDeps): ChatTabsState {
  const workflowsOpen = () => deps.chrome.openTab() === "workflows";
  const setWorkflowsOpen = (open: boolean) => {
    if (open) deps.chrome.selectTab("workflows");
    else if (deps.chrome.openTab() === "workflows") deps.chrome.selectTab(null);
  };

  createEffect(
    () => [deps.sessionId(), workflowsOpen(), deps.offline(), deps.projectId()] as const,
    ([sessionId, open, offline, projectId]) => untrack(() => {
      if (!sessionId || !open || offline) return;
      const client = getLycaonClient();
      if (!client) return;
      void refreshWorkflowState(
        deps.appStore,
        client,
        sessionId,
        projectId,
      ).catch(() => undefined);
    }, false),
  );

  return { workflowsOpen, setWorkflowsOpen };
}
