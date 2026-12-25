/** Best-effort human size; empty for zero or unknown. */
export function formatBytes(n: number | undefined): string {
  if (n == null || !Number.isFinite(n) || n <= 0) return "";
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(n < 10 * 1024 ? 1 : 0)} KB`;
  if (n < 1024 * 1024 * 1024) {
    return `${(n / (1024 * 1024)).toFixed(1)} MB`;
  }
  if (n < 1024 * 1024 * 1024 * 1024) {
    return `${(n / (1024 * 1024 * 1024)).toFixed(1)} GB`;
  }
  return `${(n / (1024 * 1024 * 1024 * 1024)).toFixed(1)} TB`;
}

const BINARY_UNITS = ["B", "KiB", "MiB", "GiB", "TiB"] as const;

/** Scale first, then let each surface choose precision and rounding. */
export function binarySize(bytes: number): { value: number; unit: string } {
  let value = Math.max(0, bytes);
  let index = 0;
  while (value >= 1024 && index < BINARY_UNITS.length - 1) {
    value /= 1024;
    index++;
  }
  return { value, unit: BINARY_UNITS[index]! };
}
