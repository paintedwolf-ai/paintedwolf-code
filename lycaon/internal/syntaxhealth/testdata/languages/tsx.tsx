import React, { useState, type ReactNode } from 'react';
interface Props<T extends object> { rows: readonly T[]; render?: (row: T, i: number) => ReactNode }
export const List = <T extends { x: number; y?: number }>({ rows, render = (r) => <b>{r.x}</b> }: Props<T>) => {
  const [a, setA] = useState<number | null>(null); let b = 1;
  for (const row of rows) {
    if (row.x === a && row.y !== b
      && (b < 3 || b > 4)) {
      while (b < 10 && a) { b += 2; }
    } else if (row.y ?? false) { continue; } else { break; }
  }
  return (
    <>
      <ul className="rows" {...{ id: 'a' }} onClick={() => { setA((v) => (v ?? 0) + 1); }}>
        {rows.filter((r) => r.x > 1).map((r, i) => <li key={i} data-x={r.x > 2 ? 'big' : `s${i}`}>{render(r, i)}</li>)}
      </ul>
      {a !== null && a > 3 ? <List.Item label="many &amp; more">text {'{'} more</List.Item> : null}
      {/* note */}<input disabled value={b as unknown as string} />
    </>
  );
};
List.Item = function Item({ label, children }: { label: string; children?: ReactNode }) { return <p title={label}>{children}</p>; };
