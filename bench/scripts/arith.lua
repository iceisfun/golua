-- Integer and float arithmetic with constants, comparisons and while loops.
local function collatz(n)
    local steps = 0
    while n ~= 1 do
        if n % 2 == 0 then
            n = n // 2
        else
            n = 3 * n + 1
        end
        steps = steps + 1
    end
    return steps
end

local best = 0
for i = 1, 2000 do
    local s = collatz(i)
    if s > best then
        best = s
    end
end

local x, acc = 1, 0.0
local seed = 42
for i = 1, 50000 do
    seed = (seed * 1103515245 + 12345) & 0x7fffffff
    local u = seed / 2147483648.0
    if u < 0.5 then
        acc = acc + u * 2.0
    elseif u >= 0.75 then
        acc = acc - u * 0.5
    else
        x = x ~ (seed >> 3)
    end
end
assert(best == 181)
