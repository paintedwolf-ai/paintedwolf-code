const REFERENCE_PATTERN = /^\{\{paintedwolf-secret:([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\}\}$/u;

export const MAX_SECRET_VARIABLE_LENGTH = 64;

export function managedSecretId(reference: string): string | null {
  return REFERENCE_PATTERN.exec(reference.trim())?.[1] ?? null;
}

/**
 * Derives a deterministic ASCII shell variable name from a secret label.
 * Matches backend secretmatch.DeriveSecretVariableName exactly.
 */
export function deriveSecretVariableName(label: string): string {
  let out = "";
  let lastUnderscore = false;
  for (const ch of label) {
    const code = ch.codePointAt(0) ?? 0;
    if (code >= 0x41 && code <= 0x5a) {
      out += ch;
      lastUnderscore = false;
    } else if (code >= 0x61 && code <= 0x7a) {
      out += String.fromCharCode(code - 32);
      lastUnderscore = false;
    } else if (code >= 0x30 && code <= 0x39) {
      out += ch;
      lastUnderscore = false;
    } else if (!lastUnderscore && out.length > 0) {
      out += "_";
      lastUnderscore = true;
    }
  }
  let stem = out.replace(/^_+|_+$/g, "");
  if (stem.length === 0) {
    stem = "SECRET";
  }
  const firstCode = stem.charCodeAt(0);
  if (firstCode >= 0x30 && firstCode <= 0x39) {
    stem = "_" + stem;
  }
  if (stem.length > MAX_SECRET_VARIABLE_LENGTH) {
    stem = stem.slice(0, MAX_SECRET_VARIABLE_LENGTH);
  }
  return stem;
}
