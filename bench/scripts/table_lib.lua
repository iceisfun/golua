-- table.insert/remove/unpack/concat and sort with a comparator.
local n = 0
local unpack, insert, remove = table.unpack, table.insert, table.remove
for r = 1, 200 do
  local t = {}
  for i = 1, 100 do insert(t, i) end
  insert(t, 1, 0)
  insert(t, 50, 0)
  for i = 1, 100 do
    local a, b, c = unpack({i, i + 1, i + 2})
    n = n + a + b + c
  end
  while #t > 0 do n = n + remove(t) end
  local s = {}
  for i = 1, 100 do s[i] = (i * 7919) % 101 end
  table.sort(s, function(a, b) return a > b end)
  n = n + s[1]
end
assert(n > 0)
