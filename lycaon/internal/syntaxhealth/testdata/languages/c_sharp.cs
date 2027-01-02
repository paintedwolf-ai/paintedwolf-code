using System;
using System.Collections.Generic;
using System.Linq;
using System.Threading.Tasks;
namespace Shop;
public record Point(int X, int Y);
public class Orders<T> where T : class {
    private readonly Dictionary<string, List<int>> rows = new();
    public int Total { get; private set; } = 3;
    public string Name => rows.Count > 0 ? "full" : "empty";
    public async Task<int> Load(IEnumerable<Point> points, Func<int, int> apply) {
        int a = 0; int b = 1;
        foreach (var point in points.Where(p => p.X > 1).OrderBy(p => { return p.Y; })) {
            if (point.X == a && point.Y != b
                && (a < 3 || b > 4)) {
                while (a < 10 && b > 0) { a += apply(a); b--; }
            } else if (point is { X: 3, Y: > 2 } match) { a = match.X; } else { break; }
        }
        var label = a switch { 1 => "one", > 5 and < 9 => "some", _ => $"{a:N2} of {b}" };
        for (int i = 0; i < 3; i++) { if (i == 1) continue; }
        try { await Task.Delay(1); } catch (Exception e) when (e.Message != null) { throw; } finally { b = 0; }
        using var stream = new System.IO.MemoryStream(); rows["a"] = new List<int> { 1, 2 };
        return rows?["a"]?.Count ?? label.Length;
    }
}
