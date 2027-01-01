/** @kind problem */
import javascript
class Kept extends CallExpr {
  Kept() { this.getCalleeName() = "walk" and not exists(this.getArgument(3)) }
  int limit() { result = 3 or (result = this.getNumArgument() and result > 1) }
  override string toString() { result = "kept" }
}
predicate close(int a, int b) { a = [1 .. 3] and (b = a + 1 or b = a * 2) }
int total(Function f) { result = count(CallExpr c | c.getEnclosingFunction() = f and c.getNumArgument() > 1 | c) }
from Kept c, int a, int b
where close(a, b) and a < c.limit() and
  (if a = 1 then b = 2 else b != 3) and
  forall(int i | i in [0 .. 2] | i < 3)
select c, "Call with " + a.toString() + " of " + b order by a desc
