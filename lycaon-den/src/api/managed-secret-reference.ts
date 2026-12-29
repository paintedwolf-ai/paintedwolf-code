import { MAX_SECRET_VARIABLE_LENGTH, RESERVED_SECRET_VARIABLES } from "./secret-variable-names.generated.ts";

const REFERENCE_PATTERN = /^\{\{paintedwolf-secret:([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\}\}$/u;

export { MAX_SECRET_VARIABLE_LENGTH };

export function managedSecretId(reference: string): string | null {
  return REFERENCE_PATTERN.exec(reference.trim())?.[1] ?? null;
}

/**
 * Derives a deterministic ASCII shell variable name from a secret label.
 * Matches backend secretmatch.DeriveSecretVariableName exactly.
 */
function deriveSecretVariableName(label: string): string {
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

/**
 * Computes a preview of the derived variable name accounting for static
 * shell/environment reservations and currently known variables in scope.
 * Matches backend secretmatch.DeriveUniqueSecretVariableName for any shared
 * finite occupied set (server-only live host env keys and concurrent DB rows
 * are not visible here). Normal occupancy exits on the first few iterations
 * via O(1) Set lookups; if every bounded fallback candidate (base 2..1024,
 * SECRET_<base> 1..1024, SECRET 2..100000) is exhausted, it terminates by
 * returning "SECRET", which does not guarantee uniqueness under complete
 * exhaustion.
 */
export function previewDerivedSecretVariableName(
  label: string,
  existing?: Iterable<string>,
): string {
  const occupied = new Set(existing ?? []);
  const taken = (cand: string) => RESERVED_SECRET_VARIABLES.has(cand) || occupied.has(cand);
  const tryStem = (stem: string, maxN: number): string | null => {
    for (let n = 2; n <= maxN; n++) {
      const suffix = `_${n}`;
      const stemLen = Math.min(stem.length, MAX_SECRET_VARIABLE_LENGTH - suffix.length);
      const cand = stem.slice(0, stemLen) + suffix;
      if (!taken(cand)) return cand;
    }
    return null;
  };

  const base = deriveSecretVariableName(label);
  if (!taken(base)) return base;

  const primary = tryStem(base, 1024);
  if (primary !== null) return primary;

  let prefixed = `SECRET_${base}`;
  if (prefixed.length > MAX_SECRET_VARIABLE_LENGTH) {
    prefixed = prefixed.slice(0, MAX_SECRET_VARIABLE_LENGTH).replace(/_+$/g, "");
  }
  if (!taken(prefixed)) return prefixed;

  const prefixedCand = tryStem(prefixed, 1024);
  if (prefixedCand !== null) return prefixedCand;

  const secretCand = tryStem("SECRET", 100000);
  if (secretCand !== null) return secretCand;

  return "SECRET";
}
