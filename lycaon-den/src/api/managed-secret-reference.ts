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

const RESERVED_SECRET_VARIABLES = new Set([
  // Shell reserved
  "IFS", "OPTIND", "OPTARG", "OPTERR", "PIPESTATUS", "RANDOM", "LINENO", "SECONDS",
  "BASH", "BASH_VERSION", "SHLVL", "PPID", "UID", "EUID", "GROUPS", "HOSTNAME",
  "HOSTTYPE", "OSTYPE", "MACHTYPE", "REPLY", "PWD", "OLDPWD", "_",
  // Base launch environment reserved
  "PATH", "HOME", "USER", "LOGNAME", "SHELL", "TERM", "LANG", "LANGUAGE",
  "LC_ALL", "LC_CTYPE", "LC_COLLATE", "LC_MESSAGES", "LC_MONETARY", "LC_NUMERIC", "LC_TIME",
  "NO_COLOR", "TMPDIR", "TMP", "TEMP", "TZ", "EDITOR", "VISUAL", "PAGER",
  "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR",
  "BASH_ENV", "ENV", "NODE_OPTIONS", "PERL5OPT", "RUBYOPT", "SSLKEYLOGFILE",
  "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
  "http_proxy", "https_proxy", "all_proxy", "no_proxy",
  "GIT_SSH_COMMAND", "GIT_TERMINAL_PROMPT", "GIT_ASKPASS", "xcrun_db",
]);

/**
 * Computes an honest preview of the derived variable name accounting for
 * shell/environment reservations and currently known variables in scope.
 */
export function previewDerivedSecretVariableName(
  label: string,
  existing?: Iterable<string>,
): string {
  const occupied = new Set(existing ?? []);
  const taken = (cand: string) => RESERVED_SECRET_VARIABLES.has(cand) || occupied.has(cand);
  const base = deriveSecretVariableName(label);
  if (!taken(base)) return base;
  for (let n = 2; n <= 1024; n++) {
    const suffix = `_${n}`;
    const stemLen = Math.min(base.length, MAX_SECRET_VARIABLE_LENGTH - suffix.length);
    const cand = base.slice(0, stemLen) + suffix;
    if (!taken(cand)) return cand;
  }
  return `SECRET_${base}`.slice(0, MAX_SECRET_VARIABLE_LENGTH);
}
