-- table.unpack accepts any value, not just tables (uses metamethods)
-- Bug: GoLua required table type; Lua 5.4 uses generic len/index

-- String: has length, but s[i] returns nil
local a, b, c, d, e = table.unpack("hello")
assert(a == nil and b == nil and c == nil and d == nil and e == nil,
    "unpack string should return nils")

-- Object with __len and __index
local mt = {
    __len = function() return 3 end,
    __index = function(_, k) return k * 10 end
}
local obj = setmetatable({}, mt)
local x, y, z = table.unpack(obj)
assert(x == 10 and y == 20 and z == 30,
    "unpack with __len/__index: " .. tostring(x) .. "," .. tostring(y) .. "," .. tostring(z))

-- There is no table check: a value that cannot supply a length or be indexed
-- fails at that operation.
local ok1, err1 = pcall(table.unpack, 42)
assert(not ok1 and err1 == "attempt to get length of a number value", "unpack(42): " .. tostring(err1))

local ok2, err2 = pcall(table.unpack, true, 1, 2)
assert(not ok2 and err2 == "attempt to index a boolean value", "unpack(true,1,2): " .. tostring(err2))

local ok3, err3 = pcall(table.unpack, nil)
assert(not ok3 and err3 == "attempt to get length of a nil value", "unpack(nil): " .. tostring(err3))

-- An empty range never touches the value.
assert(select("#", table.unpack(5, 1, 0)) == 0)

-- Normal table still works
local a, b, c = table.unpack({10, 20, 30})
assert(a == 10 and b == 20 and c == 30)

