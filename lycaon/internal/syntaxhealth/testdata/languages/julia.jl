module Orders
using Base: length
export walk
abstract type Shape end
struct Point{T<:Real} <: Shape; x::T; y::T; end
mutable struct Store; rows::Vector{Point}; total::Int; end
area(p::Point) = p.x > 3 ? p.x * 2 : -p.y
function walk(s::Store, limit::Int=3; keep=x -> x.x > 1)::Int
    a = 0; b = 1
    for (i, row) in enumerate(s.rows)
        if row.x == a && row.y != b &&
           (a < limit || b > 4)
            while a < 10 && b > 0; a += 2; b -= 1; end
        elseif i in 1:3; continue; else; break; end
    end
    names = Dict("a" => 1, :b => 2); grid = [1 2; 3 4]
    kept = [r.x^2 for r in s.rows if keep(r)]
    total = map(s.rows) do r; r.x + limit; end
    try; error("no"); catch e; b = 2; finally; a = 0; end
    label = "$(length(kept)) of $b"; f = (x, y) -> begin x + y end
    1 <= a < 3 || return f(a, grid[end, 1]')
    return sum(total; init=0) + @show(a)
end
end
