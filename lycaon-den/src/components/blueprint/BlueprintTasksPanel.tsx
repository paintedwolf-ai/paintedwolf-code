import { For, Show } from "solid-js";
import type { BlueprintTask, BlueprintTasksError } from "../../api/types.ts";
import { revealInvisibleBlueprintChars } from "../../blueprint/blueprint-workspace-modal.ts";

type Props = {
  tasks?: readonly BlueprintTask[] | null;
  tasksError?: BlueprintTasksError | null;
  tasksMissing?: boolean;
  loading?: boolean;
  stale?: boolean;
  staleMessage?: string | null;
};

/** Renders server-parsed blueprint tasks as plain DOM elements (never Markdown). */
export function BlueprintTasksPanel(props: Props) {
  const hasContent = () =>
    Boolean(
      props.loading ||
        props.stale ||
        props.tasksError ||
        props.tasksMissing ||
        props.tasks?.length,
    );

  const heading = () => {
    const tasks = props.tasks;
    if (!tasks?.length) return "Tasks";
    if (tasks.length === 1 && tasks[0]?.default) return "Tasks (1 default)";
    return `Tasks (${tasks.length})`;
  };

  return (
    <Show when={hasContent()}>
      <section
        class={[
          "den-blueprint-tasks",
          { "den-blueprint-tasks--error": Boolean(props.tasksError || props.tasksMissing) },
        ]}
        data-testid="blueprint-tasks"
      >
        <Show
          when={!props.loading && !props.stale}
          fallback={
            <p class="den-blueprint-tasks__status" data-testid="blueprint-tasks-loading">
              {props.stale
                ? props.staleMessage ||
                  "Tasks do not match the current blueprint text. Reload before approving."
                : "Loading tasks…"}
            </p>
          }
        >
          <Show
            when={props.tasksError}
            fallback={
              <Show
                when={!props.tasksMissing}
                fallback={
                  <p class="den-blueprint-tasks__error" data-testid="blueprint-tasks-missing">
                    Blueprint tasks are unavailable from the server. Reload before approving.
                  </p>
                }
              >
                <Show when={props.tasks?.length}>
                <h4 class="den-blueprint-tasks__heading" data-testid="blueprint-tasks-heading">
                  {heading()}
                </h4>
                <ul class="m-0 p-0 list-none flex flex-col gap-den-2" data-testid="blueprint-tasks-list">
                  <For each={[...(props.tasks ?? [])]}>
                    {(task) => (
                      <li
                        class="den-blueprint-tasks__item"
                        data-testid={`blueprint-task-${task.id}`}
                        data-task-default={task.default ? "true" : "false"}
                      >
                        <div class="flex items-baseline gap-den-2 min-w-0">
                          <code class="den-blueprint-tasks__id">
                            {revealInvisibleBlueprintChars(task.id)}
                          </code>
                          <span class="den-blueprint-tasks__title">
                            {revealInvisibleBlueprintChars(task.title)}
                          </span>
                        </div>
                        <Show
                          when={!task.default}
                          fallback={
                            <p
                              class="den-blueprint-tasks__meta"
                              data-testid={`blueprint-task-${task.id}-scope`}
                            >
                              One default task — may change all files.
                            </p>
                          }
                        >
                          <p
                            class="den-blueprint-tasks__meta"
                            data-testid={`blueprint-task-${task.id}-files`}
                          >
                            {"Files: "}
                            <Show
                              when={task.files?.length}
                              fallback={<span>No file limit (may change all files)</span>}
                            >
                              <For each={[...(task.files ?? [])]}>
                                {(file, idx) => (
                                  <>
                                    <Show when={idx() > 0}>{", "}</Show>
                                    <code class="den-blueprint-tasks__code">
                                      {revealInvisibleBlueprintChars(file)}
                                    </code>
                                  </>
                                )}
                              </For>
                            </Show>
                          </p>
                          <Show when={task.depends_on?.length}>
                            <p
                              class="den-blueprint-tasks__meta"
                              data-testid={`blueprint-task-${task.id}-depends-on`}
                            >
                              {"Depends on: "}
                              <For each={[...(task.depends_on ?? [])]}>
                                {(dep, idx) => (
                                  <>
                                    <Show when={idx() > 0}>{", "}</Show>
                                    <code class="den-blueprint-tasks__code">
                                      {revealInvisibleBlueprintChars(dep)}
                                    </code>
                                  </>
                                )}
                              </For>
                            </p>
                          </Show>
                          <Show when={task.verify?.length}>
                            <p
                              class="den-blueprint-tasks__meta"
                              data-testid={`blueprint-task-${task.id}-verify`}
                            >
                              {"Verify: "}
                              <For each={[...(task.verify ?? [])]}>
                                {(cmd, idx) => (
                                  <>
                                    <Show when={idx() > 0}>{", "}</Show>
                                    <code class="den-blueprint-tasks__code">
                                      {revealInvisibleBlueprintChars(cmd)}
                                    </code>
                                  </>
                                )}
                              </For>
                            </p>
                          </Show>
                        </Show>
                      </li>
                    )}
                  </For>
                </ul>
                </Show>
              </Show>
            }
          >
            {(err) => (
              <p class="den-blueprint-tasks__error" data-testid="blueprint-tasks-error">
                {err().message || err().reason}
              </p>
            )}
          </Show>
        </Show>
      </section>
    </Show>
  );
}
