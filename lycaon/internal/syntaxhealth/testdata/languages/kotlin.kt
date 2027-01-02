package shop
import kotlin.math.abs
enum class Kind(val n: Int) { ONE(1) { override fun v() = 1 }, TWO(2); open fun v() = n }
data class Point(val x: Int, val y: Int? = null)
sealed interface Shape { object None : Shape }
class Store<T : Any>(private val rows: List<T>, var total: Int = 3) : Shape {
    val size: Int get() = if (total > 3) total else -total
    var name: String = "a"; private set
    init { require(rows.isNotEmpty()) { "no rows" } }
    suspend fun walk(points: List<Point>, limit: Int, apply: (Int) -> Int): Int {
        var a = 0; var b = 1
        for (p in points) {
            if (p.x == a && p.y != b
                && (a < limit || b > 4)) {
                while (a < 10 && b > 0) { a += apply(a); b-- }
            } else if (p.y != null) { a = p.y!! } else { break }
        }
        points.filter { it.x > 1 }.map { p -> p.copy(y = 2) }.forEach { (x, y) -> println("$x of ${y ?: 0}") }
        for (i in 0 until 3) { if (i == 1) continue }
        val label = when (a) { 1, 2 -> "few"; in 3..9 -> { "some" } else -> "many" }
        val kind = when { a > 3 && b < 2 -> Kind.ONE; else -> Kind.TWO }
        try { error("no") } catch (e: IllegalStateException) { b = 2 } finally { a = 0 }
        return points.sumOf { it.x } + label.length + kind.v() + abs(a)
    }
    companion object { const val LIMIT = 3; fun <T : Any> of(vararg r: T) = Store(r.toList()) }
}
fun Point.area(): Int = x * (y ?: 1)
val chain = listOf(1)
    // doubled
    .map { it * 2 }
    // c
    ?: emptyList()

@Target(allowedTargets = [])
annotation class Marker(val names: Array<String> = [])
