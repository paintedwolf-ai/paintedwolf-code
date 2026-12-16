import { binarySize } from "../../../format/format-bytes.ts";

const number = new Intl.NumberFormat(undefined, { maximumFractionDigits: 0 });

export function formatModelBytes(bytes: number, rounding: "nearest" | "up" = "nearest"): string {
  const { value, unit } = binarySize(bytes);
  return `${number.format(rounding === "up" ? Math.ceil(value) : value)} ${unit}`;
}
