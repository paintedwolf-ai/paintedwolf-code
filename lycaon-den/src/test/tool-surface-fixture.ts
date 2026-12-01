import { fireEvent } from "@solidjs/testing-library";
import { flush } from "solid-js";

/** Deliver a user click and commit its DOM changes before inspecting the result. */
export function clickAndCommit(target: Element): void {
  fireEvent.click(target);
  flush();
}
