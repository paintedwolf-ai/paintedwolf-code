local lib = { limit:: 3, scale(x, by=2):: x * by };
local keep(rows) = [r for r in rows if r.x > 1 && (r.y < lib.limit || r.x == 4)];
function(name='app', rows=[{ x: 2, y: 1 }])
  local a = 0, b = 1;
  assert std.length(rows) > 0 : 'no rows';
  {
    name: name, kept: keep(rows),
    label: if a < b && b != 3 then 'few' else if a == b then 'same' else 'many',
    [if b > 0 then 'extra']: { deep: { deeper: [lib.scale(r.x, by=3) for r in rows] } },
    text: |||
      line %d
    ||| % b,
  } + { ['k' + i]: std.map(function(x) x + i, [1, 2]) for i in ['a', 'b'] } + { name+: '-1', hidden:: $.name, assert self.name != '' }
