defmodule Shop.Orders do
  @moduledoc "Keeps the points inside the limits."
  alias Shop.{Point, Store}
  @limits [low: 1, high: 9]
  defstruct x: 0, y: nil
  def walk(points, limit \\ 3) when is_list(points) and limit > 0 do
    a = 0; b = 1
    points
    |> Enum.filter(fn p -> p.x > a and (p.y < limit or p.x == b) end)
    |> Enum.map(&(&1.x * 2))
    |> Enum.reduce(%{total: 0}, fn x, acc ->
      if x > limit && x != b do
        case {x, acc} do
          {1, _} -> acc
          {n, %{total: t}} when n > 3 -> %{acc | total: t + n}
          _ -> if(a > b, do: acc, else: %{acc | total: -x})
        end
      else
        cond do x == 0 -> acc; true -> acc end
      end
    end)
  end
  defp low, do: @limits[:low]
  def names(rows), do: for(r <- rows, r.x > low(), into: %{}, do: {"#{r.x}", r})
  def safe(path) do
    with {:ok, text} <- File.read(path), [first | _] <- String.split(text, "\n") do {:ok, first} else _ -> :error end
  rescue
    e in RuntimeError -> {:error, e}
  end
end
