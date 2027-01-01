import Foundation
enum Kind: String, CaseIterable { case one = "1", two; indirect case none(Kind) }
struct Point<T: Comparable> : Equatable where T: Hashable { var x: T; let y: Int? }
protocol Shape { associatedtype Unit: Hashable, Comparable = Int; var area: Int { get set } }
@MainActor final class Store: NSObject {
    private(set) var total = 3 { didSet { print(total) } }; lazy var names: [String: [Int]] = [:]
    var size: Int { total > 3 ? total : -total }
    init?(rows: [Point<Int>], limit: Int = 1&<<7) { guard !rows.isEmpty else { return nil }; super.init() }
    func walk(_ points: [Point<Int>], limit: Int, apply: (Int) throws -> Int) async rethrows -> Int {
        var a = 0; var b = 1
        for p in points where p.x > 1 {
            if p.x == a && p.y != b
                && (a < limit || b > 4) {
                while a < 10 && b > 0 { a += try apply(a); b -= 1 }
            } else if let y = p.y, y != a { a = y } else { break }
        }
        points.filter { $0.x > 1 }.map { p in p.x * 2 }.forEach { print("\($0 > 2 ? "big" : "small")") }
        for i in 0..<3 { if i == 1 { continue } }
        DispatchQueue.main.async { [] in print(1) }; Task { [weak self] in self?.total = 1 }
        do { try await Task.sleep(nanoseconds: 1) } catch let e as CancellationError { print(e) } catch { b = 2 }
        switch (a, b) { case (1, 2), (3, _): return b
        case let (x, y) where x > y: return x
        @unknown default: break }
        return a > 3 ? names["a"]?.count ?? 0 : points.reduce(0) { $0 + $1.x }
    }
}
extension Point where T == Int { static func + (a: Self, b: Self) -> Self { .init(x: a.x + b.x, y: nil) } }
#if os(macOS) && !DEBUG
let kept = #selector(NSObject.copy)
#endif
