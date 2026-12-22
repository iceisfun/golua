-- table.unpack takes the length only when j is nil or absent (reference
-- tunpack uses luaL_opt, which evaluates its default lazily).
local calls = 0
local t = setmetatable({10, 20, 30}, {
  __len = function() calls = calls + 1; return 3 end,
})

local a, b = table.unpack(t, 1, 2)
assert(a == 10, "expected 10, got " .. tostring(a))
assert(b == 20, "expected 20, got " .. tostring(b))
assert(calls == 0, "__len should not run, ran " .. calls)

local x, y, z = table.unpack(t)
assert(x == 10 and y == 20 and z == 30)
assert(calls == 1)
x, y, z = table.unpack(t, 1, nil)
assert(x == 10 and y == 20 and z == 30)
assert(calls == 2)

-- An erroring __len only matters when the length is needed.
local bad = setmetatable({10, 20, 30}, {
  __len = function() error("__len called", 0) end,
})
a, b = table.unpack(bad, 1, 2)
assert(a == 10 and b == 20)
local ok, err = pcall(table.unpack, bad, 1)
assert(not ok and err == "__len called", "wrong error: " .. tostring(err))

print("OK")
