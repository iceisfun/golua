local floor, sqrt, max, min, abs, random = math.floor, math.sqrt, math.max, math.min, math.abs, math.random
math.randomseed(1, 2)
local n = 0
for i = 1, 100000 do
  local x = random(1, 1000)
  n = n + floor(sqrt(x)) + max(x, 500, i % 7) - min(x, 10) + abs(-x) + math.ceil(x / 3) + floor(math.sin(x))
end
assert(n > 0)
