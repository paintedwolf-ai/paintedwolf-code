/** Shows the folder prompt for a ready saved project with no folder agents use. */
export type NoFolderBannerInput = {
  isDraft: boolean;
  attachedRootCount: number;
  dismissed: boolean;
  chatReady: boolean;
};

export function shouldShowNoFolderBanner(input: NoFolderBannerInput): boolean {
  if (!input.chatReady) return false;
  if (input.isDraft) return false;
  if (input.attachedRootCount !== 0) return false;
  if (input.dismissed) return false;
  return true;
}
