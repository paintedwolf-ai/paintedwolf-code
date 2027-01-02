import { readFile } from 'node:fs/promises';
export class Store extends Map {
  #rows = []; static limit = 3;
  get size2() { return this.#rows.length > 3 ? 1 : 0; }
  async *walk(points, { limit = 3, ...rest } = {}) {
    let a = 0; let b = 1;
    for (const { x, y: [first] = [] } of points) {
      if (x === a && first !== b
        && (a < limit || b > 4)) {
        while (a < 10 && b) { a += 2; b--; }
      } else if (x?.y ?? rest.z) { continue; } else { break; }
    }
    points.filter((p) => p.x > 1).map(function (p) { return { ...p, [`k${p.x}`]: 1 }; }).forEach((p) => { a += p.x; });
    for (let i = 0; i < 3; i++) if (i === 1) continue; else a++
    for await (const line of rest.lines) { yield line; }
    try { await readFile('a'); } catch { b = 2; } finally { a = 0; }
    switch (a) { case 1: return b; default: break; }
    const re = /a[/]b{2,}/giu, label = a > 3 ? 'many' : `few ${b ? `of ${b}` : ''}`
    return re.test(label) && (() => ({ a, b }))();
  }
}
const run = async () => { do { await 1 } while (false) }
run().then(() => { }, (e) => { throw e })
function undo(a,b,c,d,e){if(a){e=b?c-1:d+1,O[e]={type:_,color:i}}a.flags&I&&(e=a.to-2,O[e]=null);return a}
