# frozen_string_literal: true
require 'set'; require_relative 'store'
module Shop
  Point = Struct.new(:x, :y) do def area; x > 3 ? x * 2 : -y; end end
  class Store < Base
    include Enumerable; attr_reader :rows, :total
    def initialize(rows = [], total: 3, **opts) = (@rows, @total = rows, total)
    def walk(limit, *rest, &apply)
      a = 0; b = 1
      rows.each_with_index do |row, i|
        if row.x == a && row.y != b &&
           (a < limit || b > 4)
          while a < 10 && b > 0 do a += apply.call(a); b -= 1 end
        elsif i.zero? then next else break end
      end
      kept = rows.select { |r| r.x > 1 }.map(&:x).each_with_object({}) { |x, h| h[x] = x * 2 }
      label = case a when 1, 2 then "few" when 3..9 then 'some' else "many #{b > 1 ? "of #{b}" : ''}" end
      case kept
      in { a: Integer => n, **nil } if n > 1 then b = n else b = 0 end
      begin; raise ArgumentError, 'no'; rescue ArgumentError, TypeError => e; b = 2; ensure; a = 0; end
      puts <<~TEXT if label =~ /few\s+#{a}/i
        total #{total}
      TEXT
      return %w[a b], ->(x) { x + 1 }.call(2), kept&.size unless a > 3
      yield a until a > 9
    end
  end
end
