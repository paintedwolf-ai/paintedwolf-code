import { createContext, createSignal, useContext } from "solid-js";
import type { TranscriptDisclosureKey } from "./transcript-disclosure-key.ts";

export type TranscriptDisclosureStore = {
  isOpen: (key: TranscriptDisclosureKey) => boolean;
  /** Lets imperative disclosure chrome react to changes in user intent or leases. */
  revision: () => number;
  /** Open because a person opened it, not only revealed for Find or navigation. */
  isUserOpen: (key: TranscriptDisclosureKey) => boolean;
  setUserOpen: (key: TranscriptDisclosureKey, open: boolean) => void;
  acquire: (key: TranscriptDisclosureKey, lease?: symbol) => () => void;
  /** A surface whose key changed keeps its open state and leases under the new key. */
  rename: (from: TranscriptDisclosureKey, to: TranscriptDisclosureKey) => void;
  userOpenKeys: () => TranscriptDisclosureKey[];
  restoreUserOpenKeys: (keys: readonly TranscriptDisclosureKey[]) => void;
};

/** Disclosure intent belongs to the transcript, independently of mounted rows. */
export function createTranscriptDisclosureStore(onUserChange?: () => void): TranscriptDisclosureStore {
  const rows = new Map<TranscriptDisclosureKey, { userOpen: boolean; leases: Set<symbol> }>();
  const acquisitions = new Set<{ key: TranscriptDisclosureKey }>();
  const [version, setVersion] = createSignal(0);
  const changed = () => setVersion(value=>value+1);
  const ensure = (key: TranscriptDisclosureKey) => {
    let row = rows.get(key);
    if (!row) { row = { userOpen:false, leases:new Set() }; rows.set(key,row); }
    return row;
  };
  const prune = (key: TranscriptDisclosureKey) => { const row=rows.get(key); if (row && !row.userOpen && !row.leases.size) rows.delete(key); };
  return {
    revision: version,
    isOpen: key => { version(); const row=rows.get(key); return row?.userOpen===true || Boolean(row?.leases.size); },
    isUserOpen: key => { version(); return rows.get(key)?.userOpen===true; },
    setUserOpen: (key,open) => {
      const row=ensure(key); row.userOpen=open; row.leases.clear(); prune(key); changed(); onUserChange?.();
    },
    acquire: (key,requestedLease) => {
      const lease=requestedLease ?? Symbol("disclosure");
      // A rename moves the acquisition, so its release finds the key it holds now.
      const held={ key };
      acquisitions.add(held);
      ensure(key).leases.add(lease); changed();
      return ()=>{
        if (!acquisitions.delete(held)) return;
        if (!rows.get(held.key)?.leases.delete(lease)) return;
        prune(held.key); changed();
      };
    },
    rename: (from,to) => {
      if (from===to) return;
      const row=rows.get(from);
      if (!row) return;
      rows.delete(from);
      const target=ensure(to);
      target.userOpen=target.userOpen||row.userOpen;
      for (const lease of row.leases) target.leases.add(lease);
      for (const held of acquisitions) if (held.key===from) held.key=to;
      prune(to); changed();
      if (row.userOpen) onUserChange?.();
    },
    userOpenKeys: ()=>{ version(); return [...rows].filter(([,row])=>row.userOpen).map(([key])=>key); },
    restoreUserOpenKeys: keys=>{ rows.clear(); for (const key of keys) rows.set(key,{ userOpen:true,leases:new Set() }); changed(); },
  };
}
const DisclosureContext = createContext<TranscriptDisclosureStore | null>(null);
export const TranscriptDisclosureProvider = DisclosureContext;
export const useTranscriptDisclosureStore = () => useContext(DisclosureContext) ?? undefined;
