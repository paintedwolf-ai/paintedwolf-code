export function isAllowlistedConsoleNoise(args: unknown[]): boolean {
  const first = args[0];
  // Dependency traversal warnings depend on host load; only allowlist direct warning prefixes, never arbitrary data.
  return typeof first === "string" && first.startsWith("[reactivity-store]");
}
