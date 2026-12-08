import { readFileSync } from "node:fs";
import { join } from "node:path";
import { parse } from "yaml";
import type { MessageRole } from "../api/types.ts";

// Reads wire values from their defining files, the OpenAPI vocabulary and schema;
// it defines none of its own.
const OPENAPI = join(import.meta.dirname, "../../../docs/openapi");

/** Every wire value of a vocabulary declared under `docs/openapi/vocab/`. */
export function wireVocabIds<T extends string>(name: string): T[] {
  const vocab = parse(readFileSync(join(OPENAPI, "vocab", `${name}.yaml`), "utf8")) as { values: { id: T }[] };
  return vocab.values.map((value) => value.id);
}

/** Every message role the wire declares. */
export function wireMessageRoles(): MessageRole[] {
  const schemas = parse(readFileSync(join(OPENAPI, "components/schemas/session/messages.yaml"), "utf8")) as {
    components: { schemas: { MessageRole: { enum: MessageRole[] } } };
  };
  return schemas.components.schemas.MessageRole.enum;
}
