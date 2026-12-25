import { createMemo, createUniqueId } from "solid-js";
import type { ConsequenceBand, ConsequenceCode, DetectionMatch, ToolApprovalPayload } from "../../api/types.ts";
import { APPROVALS_COPY } from "../../settings/security/approvals-copy.ts";
import { CONSEQUENCE_BAND, CONSEQUENCE_CODE } from "../../api/vocab.generated.ts";

/** Payload fields override the plan when both are present. */
export function effectiveConsequence(
  payload: ToolApprovalPayload | undefined,
): {
  consequence_band?: ConsequenceBand;
  consequence_code?: ConsequenceCode;
  detection?: DetectionMatch;
} {
  const presentation = payload?.plan.presentation;
  return {
    consequence_band: payload?.consequence_band ?? presentation?.consequence_band,
    consequence_code: payload?.consequence_code ?? presentation?.consequence_code,
    detection: presentation?.detection,
  };
}

export function isHighRiskBand(band?: ConsequenceBand | null): boolean {
  return band === CONSEQUENCE_BAND.HIGH_RISK;
}

// Secret and detection impacts come from the host, and listener and loopback
// cards name their own target; their rule citations are details.
const HIGH_RISK_CONSEQUENCE_LINE = {
  [CONSEQUENCE_CODE.SECRET]: "",
  [CONSEQUENCE_CODE.DETECTION]: "",
  [CONSEQUENCE_CODE.LOCAL_LISTEN]: "",
  [CONSEQUENCE_CODE.LOOPBACK_CONNECT]: "",
  [CONSEQUENCE_CODE.WRITE_ROOT]: APPROVALS_COPY.card.highRisk.consequence.write_root,
  [CONSEQUENCE_CODE.LOCAL_SOCKET]: APPROVALS_COPY.card.highRisk.consequence.local_socket,
  [CONSEQUENCE_CODE.DIRECT_IP]: APPROVALS_COPY.card.highRisk.consequence.direct_ip,
} as const satisfies Record<ConsequenceCode, string>;

function highRiskConsequenceLine(code: ConsequenceCode | undefined): string {
  if (!code) return "";
  return Object.hasOwn(HIGH_RISK_CONSEQUENCE_LINE, code)
    ? HIGH_RISK_CONSEQUENCE_LINE[code]
    : APPROVALS_COPY.card.highRisk.consequence.unknown;
}

export function useHighRisk(
  payload: () => {
    consequence_band?: ConsequenceBand;
    consequence_code?: ConsequenceCode;
    detection?: DetectionMatch;
  } | undefined,
  hostImpact: () => string,
) {
  const highRisk = createMemo(() => isHighRiskBand(payload()?.consequence_band));
  const consequenceText = createMemo(() =>
    highRisk()
      ? highRiskConsequenceLine(payload()?.consequence_code)
      : "",
  );
  const impactText = createMemo(() => consequenceText() || hostImpact());
  const labelId = createUniqueId();
  const impactId = createUniqueId();
  const describedBy = createMemo(() => {
    if (!highRisk()) return undefined;
    const parts = [labelId];
    if (impactText()) parts.push(impactId);
    return parts.join(" ");
  });
  return { highRisk, consequenceText, impactText, labelId, impactId, describedBy };
}
