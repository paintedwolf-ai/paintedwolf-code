import 'dart:async';
enum Kind { one, two }
class Point { final int x; final int? y; const Point(this.x, {this.y}); }
abstract class Shape<T extends Object> { T area(); }
class Store extends Shape<int> with Counted implements Comparable<Store> {
  Store(this.rows) : total = rows.length, super();
  final List<Point> rows; int total;
  @override
  int area() => total > 3 ? total * 2 : -total;
  @override
  int compareTo(Store other) { return total - other.total; }
  Future<int> walk(int limit, int Function(int) apply) async {
    var a = 0; var b = 1;
    for (final row in rows.where((r) => r.x > 1).map((r) { return r; })) {
      if (row.x == a && row.y != b
          && (a < limit || b > 4)) {
        while (a < 10 && b > 0) { a += apply(a); b--; }
      } else if (row.y != null) { a = row.y!; } else { break; }
    }
    for (var i = 0; i < 3; i++) { if (i == 1) continue; }
    try { await Future<void>.delayed(Duration.zero); } on StateError catch (e) { rethrow; } finally { b = 0; }
    final names = <String, int>{'a': 1, if (a > 2) 'b': 2, for (var i in [1, 2]) '$i': i};
    switch (a) { case 1: return b; default: break; }
    return names['a'] ?? rows.fold(0, (sum, r) { return sum + r.x; });
  }
}
mixin Counted { int count = 0; }
