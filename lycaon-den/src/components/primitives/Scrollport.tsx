import { omit, onSettled } from "solid-js";
import { dynamic, type JSX } from "@solidjs/web";
import { syncThemedScrollbar } from "../../platform/scrolling/themed-scrollbars.ts";
import {
  type ScrollportAxis,
  DEN_SCROLLPORT_AXIS_ATTR,
  DEN_SCROLLPORT_CLASS,
  DEN_SCROLLPORT_CONTENT_CLASS,
  DEN_SCROLLPORT_DEFER_ATTR,
  DEN_SCROLLPORT_VIEWPORT_CLASS,
} from "../../platform/scrolling/scrollport-frame-dom.ts";

type ContentTag = "div" | "ul" | "ol" | "dl" | "section" | "nav" | "footer" | "pre" | "form";

type DataAttributes = { [name: `data-${string}`]: string | undefined };

export type ScrollportProps = Omit<JSX.HTMLAttributes<HTMLDivElement>, "class" | "classList" | "ref" | "children" | "content"> & {
  /** Frame classes: the box's size, placement and paint. */
  class?: string;
  classList?: Record<string, boolean | undefined>;
  /** Content classes: padding and the layout of the children. */
  contentClass?: string;
  contentClassList?: Record<string, boolean | undefined>;
  /** The element holding the children, for list and landmark semantics. */
  contentAs?: ContentTag;
  /** Axes the viewport scrolls. */
  axis?: ScrollportAxis;
  /** Attaches in the mount frame, for surfaces that open already overflowing. */
  eager?: boolean;
  /** Attaches only once the frame approaches view, for frames repeated through long documents. */
  defer?: boolean;
  ref?: (frame: HTMLDivElement) => void;
  viewportRef?: (viewport: HTMLDivElement) => void;
  contentRef?: (content: HTMLElement) => void;
  /** Attributes of the element that scrolls: keyboard focus, region labels, scroll handlers. */
  viewport?: JSX.HTMLAttributes<HTMLDivElement> & DataAttributes;
  /** Attributes of the content element. */
  content?: JSX.HTMLAttributes<HTMLElement> & DataAttributes;
  children?: JSX.Element;
};

/**
 * A themed scroll surface. The frame carries the scrollbar outside the element that scrolls,
 * so the thumb never rides the scrolling thread ahead of the main thread.
 */
export function Scrollport(props: ScrollportProps) {
  const frameProps = omit(props,
    "class", "classList", "contentClass", "contentClassList", "contentAs", "axis", "eager", "defer",
    "ref", "viewportRef", "contentRef", "viewport", "content", "children",
  );
  const Content = dynamic(() => props.contentAs ?? "div");
  let frame!: HTMLDivElement;
  onSettled(() => {
    if (props.eager) syncThemedScrollbar(frame);
  });
  return (
    <div
      {...frameProps}
      ref={(el) => {
        frame = el;
        props.ref?.(el);
      }}
      class={[DEN_SCROLLPORT_CLASS, props.class, props.classList]}
      {...{
        [DEN_SCROLLPORT_AXIS_ATTR]: props.axis ?? "y",
        [DEN_SCROLLPORT_DEFER_ATTR]: props.defer ? "" : undefined,
      }}
    >
      <div
        {...props.viewport}
        ref={(el) => props.viewportRef?.(el)}
        class={DEN_SCROLLPORT_VIEWPORT_CLASS}
      >
        <Content
          {...props.content}
          ref={(el: HTMLElement) => props.contentRef?.(el)}
          class={[DEN_SCROLLPORT_CONTENT_CLASS, props.contentClass, props.contentClassList]}
        >
          {props.children}
        </Content>
      </div>
    </div>
  );
}
