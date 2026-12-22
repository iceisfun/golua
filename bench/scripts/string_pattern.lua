-- find/match/gmatch/gsub over log-like text.
local lines = {}
for i = 1, 200 do
  lines[i] = "2026-01-02 12:00:00 host" .. i .. " level=info user=alice_" .. i .. " bytes=" .. (i * 37) .. " path=/a/b/c"
end
local n = 0
for r = 1, 5 do
  for i = 1, #lines do
    local l = lines[i]
    local d, h = l:match("^(%d+%-%d+%-%d+) [%d:]+ (%w+)")
    local s, e = l:find("bytes=%d+")
    for k, v in l:gmatch("(%w+)=([%w_/]+)") do n = n + #k + #v end
    local u = l:gsub("%s+", " ")
    local w = l:gsub("(%w+)=(%w+)", "%2=%1")
    local x = l:gsub("/", "\\")
    n = n + #d + #h + e - s + #u + #w + #x
  end
end
assert(n > 0)
