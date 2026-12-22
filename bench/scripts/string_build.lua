-- tostring/tonumber, mixed string/number concat and table.concat.
local n = 0
for i = 1, 20000 do
  local s = "item" .. i
  local t = "v=" .. (i + 0.5) .. ";" .. s
  local u = tostring(i)
  local v = tonumber(u) + tonumber("3.25") + tonumber("0x1F")
  n = n + #t + #u + v
end
local parts = {}
for r = 1, 50 do
  for i = 1, 200 do parts[i] = i end
  n = n + #table.concat(parts, ",")
  for i = 1, 200 do parts[i] = "x" end
  n = n + #table.concat(parts)
end
assert(n > 0)
