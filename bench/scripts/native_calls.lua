-- Short library calls and generic for over ipairs/pairs.
local floor, max, byte, sub = math.floor, math.max, string.byte, string.sub
local text = "the quick brown fox jumps over the lazy dog"
local t = { 5, 3, 8, 1, 9, 2, 7 }
local h = 0
for i = 1, 10000 do
    h = (h * 31 + byte(text, i % #text + 1)) % 1000003
    h = max(h, floor(i / 3))
    if sub(text, 1, 3) == "the" and type(h) == "number" then
        h = h + 1
    end
    for _, v in ipairs(t) do
        h = h + v
    end
    if select("#", h, i) ~= 2 or text:len() == 0 then
        error("unreachable")
    end
end
