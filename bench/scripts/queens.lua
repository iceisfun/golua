local N = 7

local function ok(a, n, c)
    for i = 1, n - 1 do
        if a[i] == c or a[i] - i == c - n or a[i] + i == c + n then
            return false
        end
    end
    return true
end

local solutions = 0
local function add(a, n)
    if n > N then
        solutions = solutions + 1
        return
    end
    for c = 1, N do
        if ok(a, n, c) then
            a[n] = c
            add(a, n + 1)
        end
    end
end

add({}, 1)
assert(solutions == 40)
