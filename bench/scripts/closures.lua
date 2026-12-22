-- Calls that read and write captured variables.
local function counter(step)
    local n = 0
    return function(x)
        n = n + step
        return n + x
    end
end

local function map(t, f)
    for i = 1, #t do
        t[i] = f(t[i])
    end
end

local c1, c2 = counter(1), counter(2)
local total = 0
for i = 1, 50000 do
    total = total + c1(i) - c2(i)
end

local t = {}
for i = 1, 100 do
    t[i] = i
end
local scale = 3
for _ = 1, 500 do
    map(t, function(v) return (v * scale + total) % 1000 end)
end
