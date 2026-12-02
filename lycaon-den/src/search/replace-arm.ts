/** The search stage consumes pending replacement intent once on mount. */

export type ReplaceArmRequest = {
  originProjectId: string | null;
  query: string;
  replacement: string;
  /** Match flags to arm; omitted flags keep the user's saved prefs. */
  wholeWord?: boolean;
  caseSensitive?: boolean;
  regex?: boolean;
  /** Rename framing: the original symbol. Renders the rename banner. */
  renameFrom?: string;
};

let pending: ReplaceArmRequest | null = null;

export function armReplace(req: ReplaceArmRequest): void {
  pending = req;
}

/** Shell routing reads pending intent without consuming it. */
export function pendingReplaceArm(): ReplaceArmRequest | null {
  return pending;
}

export function consumeReplaceArm(): ReplaceArmRequest | null {
  const v = pending;
  pending = null;
  return v;
}

export function resetReplaceArmForTests(): void {
  pending = null;
}
