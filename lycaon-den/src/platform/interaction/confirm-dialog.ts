export type ConfirmDestructiveRequest = {
  message: string;
  title: string;
  okLabel: string;
  cancelLabel?: string;
  destructive?: boolean;
  onOpenRunning?: () => void;
  retryLabel?: string;
  onRetry?: () => void;
};

export type ConfirmDestructivePresenter = (
  req: ConfirmDestructiveRequest,
) => Promise<boolean>;

let presenter: ConfirmDestructivePresenter | null = null;

export function setConfirmDestructivePresenter(
  next: ConfirmDestructivePresenter | null,
): () => void {
  presenter = next;
  return () => {
    if (presenter === next) presenter = null;
  };
}

export async function confirmDestructive(
  req: ConfirmDestructiveRequest,
): Promise<boolean> {
  if (presenter) return presenter(req);
  return window.confirm(req.message);
}
