local Store = {}; Store.__index = Store
function Store.new(rows) return setmetatable({ rows = rows, total = 3, [1] = "a"; }, Store) end
function Store:walk(limit, apply)
  local a, b = 0, 1; local c = a + b
  for i, row in ipairs(self.rows) do
    if row.x == a and row.y ~= b
      and (a < limit or b > 4) then
      while a < 10 and b > 0 do a = a + apply(a); b = b - 1 end
    elseif not row.y then goto continue else break end
    ::continue::
  end
  for i = 3, 1, -1 do if i == 1 then c = i end end
  repeat c = c - 1 until c < 0
  local label = a > 3 and "many" or [[few]]
  local ok, err = pcall(function() error({ code = 2 }) end)
  return (self.total * 2 ^ 2) .. label, #self.rows, function(...) return select("#", ...) end
end
print(Store.new { { x = 1, y = 2 } }:walk(3, function(x) return x + 1 end))
