-- Test: clearing fields during a traversal
-- What: clearing the last array element shrinks golua's array part. If the hash
-- part once held that index as a key, next() then continued after its old slot
-- and skipped the live keys in front of it.

local function clear(t)
  local n = 0
  for k in pairs(t) do t[k] = nil n = n + 1 end
  assert(next(t) == nil, "a key was left behind")
  return n
end

-- A hash key 3 deleted before the array part grew over it.
local t = {}
t.a = 1 t[3] = 1 t[3] = nil t[1] = 1 t[2] = 1 t[3] = 1
assert(clear(t) == 4)

-- The same with many keys.
t = {}
for i = 1, 40 do t["s" .. i] = i end
for i = 2, 64, 2 do t[i] = i end
for i = 2, 64, 2 do t[i] = nil end
for i = 1, 64 do t[i] = i end
assert(clear(t) == 104)

-- Emptied while the traversal is parked on another array key.
t = {}
t.a = 1 t[2] = 1 t[2] = nil t[1] = 1 t[2] = 1 t[3] = 1
local seen = {}
for k in pairs(t) do
  seen[k] = true
  if k == 2 then t[3] = nil t[2] = nil t[1] = nil end
end
assert(seen.a and next(t, "a") == nil and #t == 0)

-- A hash key cleared while the traversal is parked on it, just past the array
-- part, keeps its place.
t = {1}
t[3] = 3 t.z = 1
assert(clear(t) == 3)

-- Random fill histories, then every permitted kind of assignment while
-- traversing.
math.randomseed(42)
local random = math.random
local names = {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, "a", "b", "c", "d", "e", 1.5, true, -1}
for _ = 1, 3000 do
  local t, live = {1, 2, 3, [5] = 5, [4] = 4}, {true, true, true, true, true}
  for _ = 1, random(0, 25) do
    local k = names[random(#names)]
    local v = random(3) > 1 and 1 or nil
    t[k], live[k] = v, v and true
  end
  local seen, mode = {}, random(4)
  local function mutate(k)
    if mode == 1 then t[k] = 2
    elseif mode == 2 then t[k] = nil live[k] = nil
    else
      local o = names[random(#names)]
      if live[o] then
        if random(3) == 1 then t[o] = nil live[o] = nil else t[o] = random(9) end
      end
    end
  end
  for k, v in pairs(t) do
    assert(live[k] and not seen[k], k)
    seen[k] = true
    mutate(k)
    if mode == 4 then
      local inner = {}
      for k2 in pairs(t) do
        assert(live[k2] and not inner[k2], k2)
        inner[k2] = true
        mutate(k2)
        if random(8) == 1 then break end
      end
    end
  end
  for k in pairs(live) do assert(seen[k], k) end
end
print("ok")
