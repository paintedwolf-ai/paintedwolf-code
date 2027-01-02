package shop
import groovy.transform.CompileStatic
@CompileStatic
class Store {
    List<Map<String, Integer>> rows = []; int total = 3
    def walk(int limit, Closure<Integer> apply) {
        int a = 0; int b = 1
        for (row in rows) {
            if (row.x == a && row.y != b
                && (a < limit || b > 4)) {
                while (a < 10 && b > 0) { a += apply(a); b-- }
            } else if (row.y) { a = row.y } else { break }
        }
        def wide = rows.findAll { it.x > 1 }
        wide.each { row -> println "${row.x} of $total" }
        for (int i = 0; i < 3; i++) { if (i == 1) continue }
        def names = [a: 1, 'b': 2]; def label = a > 3 ? 'many' : names.a ?: 'none'
        try { throw new IllegalStateException('no') } catch (IllegalStateException e) { b = 2 } finally { a = 0 }
        switch (a) { case 1: return b; case 2..4: break; default: a = 1 }
        def doubled = rows*.x.collect { it * 2 }
        return doubled.sum() ?: label
    }
}
new Store().walk(3) { it + 1 }
