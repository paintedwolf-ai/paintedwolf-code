import { createContext, Show, useContext } from "solid-js";
import type { JSX } from "@solidjs/web";
import { chromeProps } from "../../styling/ui-chrome.ts";
import { Scrollport } from "../primitives/Scrollport.tsx";
import { ChromeCloseButton } from "./ChromeCloseButton.tsx";
import { ChromeDragSurface } from "./ChromeDragSurface.tsx";

const ContextDrawerHostContext = createContext(false);

export function ContextDrawerHost(props: { children: JSX.Element }) {
  return (
    <ContextDrawerHostContext value>
      {props.children}
    </ContextDrawerHostContext>
  );
}

type Props = {
  open: boolean;
  testId: string;
  titleId: string;
  title: JSX.Element;
  closeLabel: string;
  onClose: () => void;
  scrollTestId?: string;
  closeTestId?: string;
  children: JSX.Element;
};

export function ContextDrawer(props: Props) {
  const hosted = useContext(ContextDrawerHostContext);
  const drawer = () => (
    <aside
      class="den-context-drawer"
      data-testid={props.testId}
      role="dialog"
      aria-labelledby={props.titleId}
      tabindex="-1"
      ref={(el) => {
        queueMicrotask(() => el.focus());
      }}
    >
      <header class="den-context-drawer-header" {...chromeProps()}>
        {/* The drawer covers the stage titlebar drag surface. */}
        <ChromeDragSurface class="den-context-drawer__chrome-drag" />
        <h2 id={props.titleId}>{props.title}</h2>
        <ChromeCloseButton
          class="den-context-drawer-close den-inset-icon-btn"
          label={props.closeLabel}
          testId={props.closeTestId}
          onClick={() => props.onClose()}
        />
      </header>
      <Scrollport
        class="den-context-drawer-scroll"
        contentAs="section"
        eager
        viewport={{ "data-testid": props.scrollTestId }}
      >
        {props.children}
      </Scrollport>
    </aside>
  );

  return <Show when={hosted && props.open}>{drawer()}</Show>;
}
