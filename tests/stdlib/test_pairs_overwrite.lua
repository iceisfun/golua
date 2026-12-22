-- Test: assigning to existing fields during a traversal
-- What: Lua allows it, so it must not move a key. Storing to the index just
-- past the array part used to promote the key from the hash part, and keys
-- were then visited twice or not at all.

local function double(t)
  local n = 0
  for k, v in pairs(t) do t[k] = v * 2 n = n + 1 end
  return n
end

local t = {1, 2, 3, [5] = 5, [4] = 4}
assert(double(t) == 5)
for i = 1, 5 do assert(t[i] == 2 * i, i) end
assert(#t == 5)

t = {1, 2, a = 1, [4] = 4, b = 2, [3] = 3, c = 3, [6] = 6, [5] = 5}
assert(double(t) == 9)
for i = 1, 6 do assert(t[i] == 2 * i, i) end
assert(t.a == 2 and t.b == 4 and t.c == 6)

-- rawset, float keys, and assigning to keys other than the current one.
t = {1, 2, 3, [5] = 5, [4] = 4, x = 0}
local seen = {}
for k in pairs(t) do
  assert(not seen[k], k)
  seen[k] = true
  for i = 5, 1, -1 do rawset(t, i + 0.0, -i) end
end
for i = 1, 5 do assert(seen[i] and t[i] == -i) end
assert(seen.x)

-- Keys that stayed in the hash part are found when the table grows on.
t = {1, 2, 3, [5] = 5, [4] = 4}
double(t)
for i = 6, 100 do t[i] = 2 * i end
assert(#t == 100)
local i = 0
for k, v in ipairs(t) do i = i + 1 assert(k == i and v == 2 * i) end
assert(i == 100 and double(t) == 100)

-- next accepts any existing key, also one added after a traversal that was
-- left early.
t = {a = 1, b = 2}
for _ in pairs(t) do break end
t.c = 3
assert(pcall(next, t, "c"))

-- A nested traversal left early in the hash part has no effect on the outer one.
t = {}
t.a = 1 t[3] = 1 t[3] = nil t[1] = 1 t[2] = 1 t[3] = 1
local n = 0
for _ in pairs(t) do
  n = n + 1
  for k in pairs(t) do if k == "a" then break end end
end
assert(n == 4, n)
print("ok")
