import type { Readable } from 'node:stream';
export enum Kind { One = 1, Two = One << 1 }
type Keys<T> = { readonly [K in keyof T as `get${string & K}`]?: T[K] extends (infer U)[] ? U : never };
interface Point { x: number; y?: number; (a: string): void; new (a: string): Point }
declare module 'shop' { export function area(p: Point): number; }
abstract class Store<T extends object = {}> implements Iterable<T> {
  static #count = 0; private readonly names: Record<string, number[]> = {};
  constructor(protected rows: T[], public total?: number) {}
  *[Symbol.iterator](): Iterator<T> { yield* this.rows; }
  abstract area(): number;
  async walk<R>(points: Point[], limit = 3, apply: (v: number) => number): Promise<R | undefined> {
    let a = 0; let b = 1;
    for (const { x, y } of points) {
      if (x === a && y !== b
        && (a < limit || b > 4)) {
        while (a < 10 && b > 0) { a += apply(a); b--; }
      } else if (y!) { continue; } else { break; }
    }
    const kept = points.filter((p): p is Point => p.x > 1).map((p) => { return p.y ?? 0; });
    const label = a > 3 ? 'many' : a < 1 ? `few ${kept.length}` : ('some' as const) satisfies string;
    try { await Promise.all<number>([]); } catch (e: unknown) { if (e instanceof Error) throw e; } finally { a = 0; }
    switch (a) { case Kind.One: return; default: break; }
    return (<any>label) as R;
  }
}
function pick(a: string): string; function pick(a: number): number; function pick(a: any) { return a; }
