package shop
import scala.collection.mutable.{Map => MMap, _}
sealed trait Kind { def v: Int = 1 }
case object One extends Kind; case class Two(x: Int, y: Option[Int] = None) extends Kind
class Store[T <: AnyRef](private val rows: List[T], var total: Int = 3) extends Serializable with Ordered[Store[T]] {
  override def compare(other: Store[T]): Int = { total - other.total }
  lazy val names = MMap("a" -> 1, "b" -> 2)
  def walk(points: Seq[Two], limit: Int)(apply: Int => Int): Int = {
    var a = 0; var b = 1
    for (p <- points if p.x > 1; q = p.x) {
      if (p.x == a && q != b
        && (a < limit || b > 4)) {
        while (a < 10 && b > 0) { a += apply(a); b -= 1 }
      } else if (p.y.isDefined) { a = p.y.get } else { b = 0 }
    }
    val kept = points.filter { _.x > 1 }.map { p => p.copy(y = Some(2)) }.collect { case Two(x, Some(y)) if y > 1 => x }
    val label = a match { case 1 | 2 => "few"; case n if n > 3 => s"many ${n + 1}"; case _ => "none" }
    val pairs = for { i <- 0 until 3; j <- Seq(1, 2) if i != j } yield (i, j)
    try { throw new Exception("no") } catch { case e: RuntimeException => b = 2 } finally { a = 0 }
    kept.foldLeft(0) { (sum, x) => sum + x } + (if (a > 3) 1 else pairs.size) + label.length
  }
}
object Store { implicit val limit: Int = 3; def apply(rows: String*) = new Store(rows.toList) }
