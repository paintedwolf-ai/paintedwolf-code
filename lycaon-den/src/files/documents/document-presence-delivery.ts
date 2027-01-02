import * as Y from "yjs";
import type { EditorSelection } from "@codemirror/state";
import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { EditorPresenceRange } from "../../api/types.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import { encodeUpdate } from "./document-outbox.ts";

type PresenceHost = {
  client: () => LycaonClient | null;
  text: () => Y.Text;
  address: () => { projectId: string; documentId: string; clientId: string; incarnation: string };
  stopped: () => boolean;
  closing: () => boolean;
  /** Obtains a new replica identity after the host refused the present one. */
  synchronize: () => Promise<void>;
};

/** Sends this window's selection to the document's other participants, newest state only. */
export class DocumentPresenceDelivery {
  private heartbeat: ReturnType<typeof setInterval> | undefined;
  private timer: ReturnType<typeof setTimeout> | undefined;
  private inFlight: Promise<void> | undefined;
  private again = false;
  private selection: { ranges: EditorPresenceRange[]; main: number } = { ranges: [], main: 0 };

  constructor(private readonly host: PresenceHost) {}

  get delivery(): Promise<void> | undefined { return this.inFlight; }

  start(): void {
    this.heartbeat = setInterval(() => this.send(), 25_000);
  }

  stop(): void {
    clearTimeout(this.timer);
    clearInterval(this.heartbeat);
  }

  publish(selection: EditorSelection): void {
    if (this.host.stopped()) return;
    const encode = (position: number) => encodeUpdate(Y.encodeRelativePosition(Y.createRelativePositionFromTypeIndex(this.host.text(), position)));
    const ranges = selection.ranges.length <= 256 ? selection.ranges : [selection.main];
    this.selection = { ranges: ranges.map(range => ({ anchor: encode(range.anchor), head: encode(range.head) })),
      main: ranges.length === selection.ranges.length ? selection.mainIndex : 0 };
    if (this.timer) return;
    this.timer = setTimeout(() => {
      this.timer = undefined;
      this.send();
    }, 75);
  }

  clear(): void {
    clearTimeout(this.timer);
    this.timer = undefined;
    this.selection = { ranges: [], main: 0 };
    this.send();
  }

  private get idle(): boolean { return this.host.closing() || this.host.stopped(); }

  private send(): void {
    if (this.idle) return;
    this.again = true;
    if (this.inFlight) return;
    this.inFlight = this.deliver().finally(() => {
      this.inFlight = undefined;
      if (this.again) this.send();
    });
  }

  private async deliver(): Promise<void> {
    while (this.again && !this.idle) {
      this.again = false;
      const client = this.host.client();
      if (!client) return;
      const publish = () => {
        const { projectId, documentId, clientId, incarnation } = this.host.address();
        return client.publishEditorDocumentPresence(projectId, documentId, { client_id: clientId, incarnation, ...this.selection });
      };
      try { await publish(); }
      catch (error) {
        if (!(error instanceof LycaonApiError) || error.code !== API_ERROR_CODE.EDITOR_REPLICA_IDENTITY) continue;
        try {
          await this.host.synchronize();
          if (!this.idle) await publish();
        } catch { /* The heartbeat retries after connectivity recovers. */ }
      }
    }
  }
}
