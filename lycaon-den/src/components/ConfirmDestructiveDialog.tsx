import { ChromeDragSurface } from "./shell/ChromeDragSurface.tsx";
import { For, Show, createEffect, createSignal } from "solid-js";
import { ResidentPortal } from "./primitives/ResidentPortal.tsx";
import {
  setConfirmDestructivePresenter,
  type ConfirmDestructiveRequest,
} from "../platform/interaction/confirm-dialog.ts";
import { createModalFocusTrap } from "../platform/interaction/modal-focus-trap.ts";
import { chromeProps } from "../styling/ui-chrome.ts";
import { DenButton } from "./primitives/DenButton.tsx";

type DialogProps = {
  request: ConfirmDestructiveRequest | null;
  onCancel: () => void;
  onConfirm: () => void;
};

function messageLines(message: string): string[] {
  return message.split(/\n+/).map((line) => line.trim()).filter(Boolean);
}

export function ConfirmDestructiveDialog(props: DialogProps) {
  let dialogEl: HTMLDivElement | undefined;
  let cancelEl: HTMLButtonElement | undefined;
  createModalFocusTrap(() => props.request != null, () => dialogEl, {
    onEscape: () => props.onCancel(),
    initialFocus: () => cancelEl,
  });
  return (
    <Show when={props.request} keyed>
      {(req) => (
        <ResidentPortal mount={document.body}>
          <div
            class="den-dialog-backdrop den-dialog-backdrop--viewport"
            onClick={(e) => {
              if (e.target === e.currentTarget) props.onCancel();
            }}
          >
            <ChromeDragSurface class="den-dialog-backdrop__chrome-drag" />
            <div
              ref={dialogEl}
              class="den-dialog"
              role="alertdialog"
              aria-modal="true"
              aria-labelledby="confirm-destructive-title"
              data-testid="confirm-destructive-dialog"
            >
              <header class="den-dialog__header" {...chromeProps()}>
                <h2 id="confirm-destructive-title" data-testid="confirm-destructive-title">{req.title}</h2>
              </header>
              <div class="den-dialog__body" data-testid="confirm-destructive-body">
                <For each={messageLines(req.message)}>
                  {(line) => <p class="den-dialog__hint">{line}</p>}
                </For>
              </div>
              <footer class="den-dialog__footer">
                <Show when={req.onOpenRunning} keyed>
                  {(openRunning) => (
                    <DenButton
                      variant="ghost"
                      data-testid="confirm-destructive-open-running"
                      onClick={() => {
                        props.onCancel();
                        openRunning();
                      }}
                    >
                      Open Running
                    </DenButton>
                  )}
                </Show>
                <Show when={req.onRetry} keyed>
                  {(retry) => (
                    <DenButton
                      variant="ghost"
                      data-testid="confirm-destructive-retry"
                      onClick={() => {
                        retry();
                        props.onCancel();
                      }}
                    >
                      {req.retryLabel ?? "Retry check"}
                    </DenButton>
                  )}
                </Show>
                <DenButton
                  variant="ghost"
                  data-testid="confirm-destructive-cancel"
                  ref={(el) => (cancelEl = el)}
                  autofocus
                  onClick={() => props.onCancel()}
                >
                  {req.cancelLabel ?? "Cancel"}
                </DenButton>
                <DenButton
                  variant={req.destructive === false ? "primary" : "danger"}
                  data-testid="confirm-destructive-ok"
                  onClick={() => props.onConfirm()}
                >
                  {req.okLabel}
                </DenButton>
              </footer>
            </div>
          </div>
        </ResidentPortal>
      )}
    </Show>
  );
}

type Queued = {
  request: ConfirmDestructiveRequest;
  resolve: (ok: boolean) => void;
};

/** Registers the in-app presenter for `confirmDestructive`. */
export function ConfirmDestructiveHost() {
  const [active, setActive] = createSignal<Queued | null>(null);
  const waiting: Queued[] = [];
  let current: Queued | undefined;
  let disposed = false;

  const settle = (ok: boolean) => {
    current?.resolve(ok);
    current = waiting.shift();
    setActive(current ?? null);
  };

  createEffect(() => undefined, () => {
    const unregister = setConfirmDestructivePresenter((request) => (
      new Promise<boolean>((resolve) => {
        const item: Queued = { request, resolve };
        if (current) {
          waiting.push(item);
          return;
        }
        current = item;
        // Let the opening click (context menu dismiss) finish first.
        queueMicrotask(() => {
          if (!disposed && current === item) setActive(item);
        });
      })
    ));
    return () => {
      disposed = true;
      unregister();
      current?.resolve(false);
      current = undefined;
      for (const queued of waiting.splice(0)) queued.resolve(false);
    };
  });

  return (
    <ConfirmDestructiveDialog
      request={active()?.request ?? null}
      onCancel={() => settle(false)}
      onConfirm={() => settle(true)}
    />
  );
}
