import { createSignal, For, Show } from "solid-js";
import type { GitPullRequest } from "../../api/http-capabilities/git.ts";
import type { GitPullDiverged, GitPullResult } from "../../api/types.ts";
import type { GitWorkspaceStatus } from "../../chat/actions/git-workspace-status.ts";
import { DenButton } from "../primitives/DenButton.tsx";

export type PullAction = (join?: GitPullRequest["join"]) => Promise<GitPullResult | undefined> | void;

/** The commit a pull was asked for; its answer says nothing about another. */
function checkoutKey(status: GitWorkspaceStatus | undefined): string {
  return JSON.stringify([status?.repo_id, status?.worktree_id, status?.branch, status?.head_sha]);
}

export function createPullChoice(
  status: () => GitWorkspaceStatus | undefined,
  onPull: PullAction,
) {
  const [answer, setAnswer] = createSignal<{ checkout: string; result: GitPullResult }>();
  return {
    pull: async (join?: GitPullRequest["join"]) => {
      const checkout = checkoutKey(status());
      setAnswer(undefined);
      const result = await onPull(join);
      if (result && (result.diverged || result.conflicts?.length)) setAnswer({ checkout, result });
    },
    result: () => {
      const current = answer();
      return current?.checkout === checkoutKey(status()) ? current.result : undefined;
    },
  };
}

function divergedSentence(sides: GitPullDiverged): string {
  const here = sides.branch || "The checked-out commit";
  const both = `${here} and ${sides.remote}/${sides.remote_branch} both have new commits.`;
  return sides.setting ? `${both} A pull can't follow the Git setting ${sides.setting}.` : both;
}

/** What stopped the last pull, with the ways to join when both sides have commits. */
export function GitPullChoice(props: {
  choice: ReturnType<typeof createPullChoice>;
  disabled: boolean;
}) {
  return (
    <Show when={props.choice.result()}>
      {(result) => (
        <div class="git-checkout__result" role="status" data-testid="git-pull-result">
          <Show
            when={result().diverged}
            fallback={
              <>
                <p>The pull conflicts and was not applied. Nothing changed.</p>
                <ul>
                  <For each={result().conflicts}>{(path) => <li>{path}</li>}</For>
                </ul>
              </>
            }
          >
            {(sides) => (
              <>
                <p>{divergedSentence(sides())}</p>
                <div class="git-checkout__actions">
                  <DenButton
                    variant="secondary"
                    compact
                    data-testid="git-pull-merge"
                    disabled={props.disabled}
                    onClick={() => void props.choice.pull("merge")}
                  >
                    Merge
                  </DenButton>
                  <DenButton
                    variant="secondary"
                    compact
                    data-testid="git-pull-rebase"
                    disabled={props.disabled}
                    onClick={() => void props.choice.pull("rebase")}
                  >
                    Rebase
                  </DenButton>
                </div>
              </>
            )}
          </Show>
        </div>
      )}
    </Show>
  );
}
