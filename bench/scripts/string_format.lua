-- string.format as used for log lines, keys and report rows.
local fmt = string.format
local n = 0
for i = 1, 20000 do
  local a = fmt("user:%d", i)
  local b = fmt("%s=%s;", "key", a)
  local c = fmt("[%5d] %-10s %.2f%%", i, "item", i / 7)
  local d = fmt("%04x-%08X", i, i * 2654435761)
  n = n + #a + #b + #c + #d
end
assert(n > 0)
