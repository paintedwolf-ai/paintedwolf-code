namespace Shop;
use namespace HH\Lib\{C, Vec};
enum Kind: string { ONE = 'one'; TWO = 'two'; }
type Row = shape('x' => int, ?'y' => int);
abstract class Base { abstract public function area(): int; }
final class Store extends Base implements \Countable {
  private vec<Row> $rows = vec[]; private dict<string, int> $names = dict['a' => 1];
  public function __construct(private int $total) {}
  public function count(): int { return C\count($this->rows); }
  <<__Override>>
  public function area(): int { return $this->total > 3 ? $this->total * 2 : -1; }
  public async function walk(int $limit, (function(int): int) $apply): Awaitable<int> {
    $a = 0; $b = 1;
    foreach ($this->rows as $i => $row) {
      if ($row['x'] === $a && $i !== $b
          && ($a < $limit || $b > 4)) {
        while ($a < 10 && $b > 0) { $a += $apply($a); $b--; }
      } else if ($i > 3) { continue; } else { break; }
    }
    $kept = Vec\map($this->rows, $row ==> { return $row['x']; });
    try { await \HH\Asio\usleep(1); } catch (\Exception $e) { throw $e; } finally { $b = 0; }
    switch ($a) { case 1: return $b; default: break; }
    return $this->names['a'] ?? C\count(Vec\filter($kept, $x ==> $x > 1));
  }
}
