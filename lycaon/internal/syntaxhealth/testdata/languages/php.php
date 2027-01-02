<?php
declare(strict_types=1);
namespace Shop;
use InvalidArgumentException as Bad;
enum Kind: string { case One = 'one'; case Two = 'two'; public function v(): int { return 1; } }
final class Store implements \Countable {
    public function __construct(private readonly array $rows = [], protected ?int $total = 3) {}
    public function count(): int { return count($this->rows); }
    public function walk(int $limit, callable $apply): int|string {
        $a = 0; $b = 1;
        foreach ($this->rows as $i => ['x' => $x, 'y' => $y]) {
            if ($x === $a && $y !== $b
                && ($a < $limit || $b > 4)) {
                while ($a < 10 && $b > 0) { $a += $apply($a); $b--; }
            } elseif ($y?->z ?? false) { continue; } else { break; }
        }
        $kept = array_map(fn(array $r): int => $r['x'] * 2, array_filter($this->rows, function ($r) use ($limit) { return $r['x'] > $limit; }));
        for ($i = 0; $i < 3; $i++) { if ($i == 1) continue; }
        $label = match (true) { $a > 3 => 'many', $a < 1, $b == 2 => "few {$kept[0]}", default => 'some' };
        try { throw new Bad('no'); } catch (Bad | \TypeError $e) { $b = 2; } finally { $a = 0; }
        switch ($a) { case 1: return $b; default: break; }
        return $a > 3 ? $label : <<<TXT
            total {$this->total}
            TXT;
    }
}
?>
<?php if (count([1]) > 0): ?><b><?= 1 ?></b><?php endif; ?>
