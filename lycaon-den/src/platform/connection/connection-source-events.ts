import { receiveSourceViewEvent } from "../../ui/paged-view/source-view-session.ts";
import { applyAgentPresenceEvent } from "../../files/components/agent-presence-store.ts";
import { applySourceChangesEvent } from "../../files/source/source-events.ts";
import { applySourceOperationEvent } from "../../store/source-operations.ts";
import { applySourceIndexCoverageEvent } from "../../files/source/source-index-events.ts";
import { applyFileBriefingEvent } from "../../files/components/file-briefing-live.ts";
import { applyBriefingEvent } from "../../briefing/briefing-live.ts";
import { receiveEditorDocumentEvent } from "../../files/documents/editor-document.ts";
import { notifyArtifactChanged } from "../../chat/visual/artifact-change-store.ts";
import { applyProjectBackgroundEvent } from "../../project/project-background-store.ts";
import {
  applyWatchRunUpdatedEvent,
  applyWatchUpdatedEvent,
} from "../../watches/watches-store.ts";
import { fileSummariesEnabled, fileSummariesSettingKnown } from "../../settings/editor/file-summary-settings.ts";
import type { TopicHandlers } from "../../api/events.ts";
import { EVENT_SCOPE_KIND } from "../../api/vocab.generated.ts";
export const connectionSourceEvents: TopicHandlers = {
  source_view: (ev) => receiveSourceViewEvent(ev),
  source_changed: (ev) => {
    applySourceChangesEvent(ev);
  },
  source_operation: (ev) => {
    applySourceOperationEvent(ev);
  },
  source_index: (ev) => {
    applySourceIndexCoverageEvent(ev);
  },
  file_briefing: (ev) => {
    if (fileSummariesSettingKnown() && fileSummariesEnabled()) {
      applyFileBriefingEvent(ev);
    }
  },
  briefing: (ev, scope) => {
    if (scope.kind === EVENT_SCOPE_KIND.PROJECT && fileSummariesSettingKnown() && fileSummariesEnabled()) {
      applyBriefingEvent(scope.project_id, ev);
    }
  },
  editor_document: (ev) => {
    receiveEditorDocumentEvent(ev);
  },
  agent_presence: (ev) => {
    applyAgentPresenceEvent(ev);
  },
  project_background: (ev) => {
    applyProjectBackgroundEvent(ev);
  },
  artifact: (ev) => {
    notifyArtifactChanged(ev);
  },
  "watch.updated": (ev) => {
    applyWatchUpdatedEvent(ev);
  },
  "watch_run.updated": (ev) => {
    applyWatchRunUpdatedEvent(ev);
  },
};
