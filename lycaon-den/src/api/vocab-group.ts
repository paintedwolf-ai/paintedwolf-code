/** Keys whose generated group list includes the named group. */
export type VocabGroupMembers<
  Table extends Record<string, readonly string[]>,
  Group extends Table[keyof Table][number],
> = {
  [Value in keyof Table]: Group extends Table[Value][number] ? Value : never;
}[keyof Table];
