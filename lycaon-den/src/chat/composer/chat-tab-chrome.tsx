import {
  createContext,
  createEffect,
  createStore,
  snapshot,
  useContext,
  type Accessor,
  type ParentProps,
} from "solid-js";
import { type TabId } from "../../components/chatview/tabs.ts";
import { focusRegionContainsActive } from "../../shortcuts/focus-region.ts";

export type ChatTabChromeValue = {
  openTab: Accessor<TabId | null>;
  panelRetracted: Accessor<boolean>;
  tabRefocus: Accessor<number>;
  selectTab: (next: TabId | null) => void;
  setPanelRetracted: (retracted: boolean) => void;
  syncPanelHeight: (heightPx: number) => void;
  panelHeightPx: Accessor<number>;
};

const ChatTabChromeContext = createContext<ChatTabChromeValue | null>(null);

export function useChatTabChrome(): ChatTabChromeValue {
  const ctx = useContext(ChatTabChromeContext);
  if (!ctx) {
    throw new Error("ChatTabChromeProvider is required");
  }
  return ctx;
}

type ProviderProps = ParentProps & {
  sessionKey: string;
};

export function ChatTabChromeProvider(props: ProviderProps) {
  const [view, publish] = createStore({
    openTab: null as TabId | null,
    panelRetracted: false,
    tabRefocus: 0,
    panelHeightPx: 0,
  });

  const read = <Key extends keyof typeof view>(key: Key) => {
    void view[key];
    return snapshot(view)[key];
  };

  createEffect(() => props.sessionKey, () => {
    publish((draft) => {
      draft.openTab = null;
      draft.panelRetracted = false;
      draft.panelHeightPx = 0;
    });
  });

  const value: ChatTabChromeValue = {
    openTab: () => read("openTab"),
    panelRetracted: () => read("panelRetracted"),
    tabRefocus: () => read("tabRefocus"),
    selectTab: (next) => {
      // Active text regions keep their caret.
      const refocus = !focusRegionContainsActive("composer") && !focusRegionContainsActive("find");
      publish((draft) => {
        draft.panelRetracted = false;
        draft.openTab = next;
        if (refocus) draft.tabRefocus++;
      });
    },
    setPanelRetracted: (retracted) => {
      publish((draft) => { draft.panelRetracted = retracted; });
    },
    syncPanelHeight: (heightPx) => {
      publish((draft) => { draft.panelHeightPx = heightPx; });
    },
    panelHeightPx: () => read("panelHeightPx"),
  };

  return (
    <ChatTabChromeContext value={value}>
      {props.children}
    </ChatTabChromeContext>
  );
}
