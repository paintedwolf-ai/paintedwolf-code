import { readFileSync } from "node:fs";
import { join } from "node:path";
import { parse } from "yaml";

const OPENAPI = join(import.meta.dirname, "../../../docs/openapi");

/** Every wire value of a vocabulary declared under `docs/openapi/vocab/`. */
export function wireVocabIds<T extends string>(name: string): T[] {
  const vocab = parse(readFileSync(join(OPENAPI, "vocab", `${name}.yaml`), "utf8")) as { values: { id: T }[] };
  return vocab.values.map((value) => value.id);
}
