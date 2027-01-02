from __future__ import annotations
import asyncio, contextlib
from dataclasses import dataclass
@dataclass(frozen=True)
class Point: x: int; y: int | None = None
class Store[T]:
    """Keeps rows."""
    def __init__(self, rows: list[T], *, total: int = 3) -> None: self.rows = rows; self.total = total
    async def walk(self, limit: int, apply=lambda v: v + 1, *args, **kwargs):
        a = 0; b = 1
        for i, row in enumerate(self.rows):
            if (row.x == a and row.y != b
                    and (a < limit or b > 4)):
                while a < 10 and b > 0: a += apply(a); b -= 1
            elif 1 <= i < 3: continue
            else: break
        kept = {r.x: [s for s in "ab" if s != "a"] for r in self.rows if r.x > 1}
        match a, kept:
            case 1 | 2, {"k": v, **rest} if v: b = 2
            case Point(x=0), _: pass
            case _: label = "many" if a > 3 else f"few {b!r:>{a + 4}} {'x' if a else 'y'}"
        try: await asyncio.sleep(0)
        except (ValueError, TypeError) as e: raise RuntimeError("no") from e
        finally: a = 0
        with contextlib.suppress(OSError), open("a") as f: (n := f.read())
        return sorted(self.rows, key=lambda r: (r.x, -r.y)), not a, *args
