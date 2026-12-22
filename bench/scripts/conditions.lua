-- filtering, tokenizing and grid scanning: conditions built from and/or
local items = {}
for i = 1, 200 do
    items[i] = { id = i, kind = i % 3 == 0 and "a" or "b", qty = i % 17, active = i % 5 ~= 0 }
end
local function select_items(min, max)
    local n = 0
    for i = 1, #items do
        local it = items[i]
        if it.active and it.qty >= min and it.qty <= max and (it.kind == "a" or it.id > 100) then
            n = n + 1
        end
    end
    return n
end
local byte = string.byte
local src = ("local x1 = foo(bar_2, 34) + 0x1F -- done\n"):rep(8)
local function count_words(s)
    local n, i, len = 0, 1, #s
    while i <= len do
        local c = byte(s, i)
        if c >= 97 and c <= 122 or c >= 65 and c <= 90 or c == 95 then
            n = n + 1
            repeat
                i = i + 1
                c = byte(s, i)
            until not c or not (c >= 97 and c <= 122 or c >= 65 and c <= 90 or c >= 48 and c <= 57 or c == 95)
        else
            i = i + 1
        end
    end
    return n
end
local W, H = 40, 40
local grid = {}
for i = 1, W * H do grid[i] = i * 7 % 5 == 0 end
local function neighbours()
    local total = 0
    for y = 0, H - 1 do
        for x = 1, W do
            local i = y * W + x
            if x > 1 and grid[i - 1] then total = total + 1 end
            if x < W and grid[i + 1] then total = total + 1 end
            if y > 0 and grid[i - W] then total = total + 1 end
            if y < H - 1 and grid[i + W] then total = total + 1 end
        end
    end
    return total
end
local a, b, c = 0, 0, 0
for _ = 1, 40 do
    a = a + select_items(3, 12)
    b = b + count_words(src)
    c = c + neighbours()
end
