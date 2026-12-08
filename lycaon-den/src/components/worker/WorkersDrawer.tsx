import type { WorkerTask } from "../../api/types.ts";
import type { ResolveProjectRoot } from "../../api/project-path.ts";
import {
  findSessionWorker,
  workerJobRef,
  workerAgentLabel,
  type WorkerDrawerFocus,
} from "../../chat/worker/workers-model.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { ContextDrawer } from "../shell/ContextDrawer.tsx";
import { WorkerTranscript } from "./WorkerTranscript.tsx";

type Props = {
  open: boolean;
  appStore: AppStore;
  projectDir: string;
  rootRefs?: readonly ResolveProjectRoot[];
  workers: WorkerTask[];
  selectedId: string | null;
  scrollToFocus?: WorkerDrawerFocus;
  onScrollToFocusHandled?: () => void;
  onClose: () => void;
};

// Worker selection belongs to the Workers tab.
export function WorkersDrawer(props: Props) {
  const selected = () =>
    findSessionWorker(
      props.workers,
      workerJobRef(props.selectedId),
      props.appStore.state.workers,
    ) ?? null;

  return (
    <ContextDrawer
      open={props.open}
      testId="workers-drawer"
      titleId="workers-drawer-title"
      title={selected() ? workerAgentLabel(selected() as WorkerTask) : "Worker"}
      closeLabel="Close worker"
      onClose={() => props.onClose()}
      closeTestId="workers-drawer-close"
      scrollTestId="worker-transcript"
    >
      <WorkerTranscript
        workerId={props.selectedId}
        workers={props.workers}
        appStore={props.appStore}
        projectDir={props.projectDir}
        rootRefs={props.rootRefs}
        scrollToFocus={props.scrollToFocus}
        onScrollToFocusHandled={props.onScrollToFocusHandled}
      />
    </ContextDrawer>
  );
}
