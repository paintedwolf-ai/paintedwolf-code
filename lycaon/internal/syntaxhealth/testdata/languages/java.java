package shop;
import java.util.*;
import java.util.function.*;
public class Store<T extends Comparable<T>> implements Iterable<T> {
    private final List<T> rows = new ArrayList<>(); private int total = 3;
    enum Kind { ONE { int v() { return 1; } }, TWO; int v() { return 2; } }
    record Point(int x, int y) { Point { if (x < 0) throw new IllegalArgumentException(); } }
    @Override public Iterator<T> iterator() { return rows.iterator(); }
    public <R> int walk(Collection<Point> points, IntUnaryOperator apply) throws Exception {
        int a = 0; int b = 1;
        for (Point p : points) {
            if (p.x() == a && p.y() != b
                && (a < 3 || b > 4)) {
                while (a < 10 && b > 0) { a += apply.applyAsInt(a); b--; }
            } else if (p instanceof Point(int x, int y) && x > 2) { a = y; } else { break; }
        }
        points.stream().filter(p -> p.x() > 1).map(p -> { return p.y(); }).forEach(System.out::println);
        for (int i = 0; i < 3; i++) { if (i == 1) continue; }
        try (var in = new java.io.StringReader("a")) { in.read(); } catch (RuntimeException | Error e) { throw e; } finally { b = 0; }
        String label = switch (a) { case 1, 2 -> "few"; default -> { yield a > 3 ? "many" : "none"; } };
        int[][] grid = {{1, 2}, {3}}; Runnable r = () -> { total++; }; r.run();
        return a >>> 2 | grid[0][1] + label.length();
    }
}
