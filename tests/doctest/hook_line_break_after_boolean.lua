-- Line events of a jump that follows an and/or or comparison value, matched
-- against reference Lua's line-hook traces. A boolean that comes from a test is
-- loaded without a jump, so nothing skips the jump the next statement starts
-- with; an operand kept as the value jumps on and goes to the final target.
local function trace(value, x, y)
  local src = "local x, y = ...\nwhile true do\n  local v = " .. value ..
    "\n  if true then break end\n  x = 2\nend\nreturn x"
  local f, t = assert(load(src)), {}
  debug.sethook(function(_, l)
    if debug.getinfo(2, "S").source == src then t[#t + 1] = l end
  end, "l")
  f(x, y)
  debug.sethook()
  return table.concat(t, " ")
end

print(trace("x or 3", 1, 2))
--> =1 3 7
print(trace("x or 3", 3, 1))
--> =1 3 7
print(trace("x == 1", 1, 2))
--> =1 3 4 7
print(trace("x == 1", 3, 1))
--> =1 3 4 7
print(trace("x < y", 1, 2))
--> =1 3 4 7
print(trace("x < y", 3, 1))
--> =1 3 4 7
print(trace("not (x == 1)", 1, 2))
--> =1 3 4 7
print(trace("not (x == 1)", 3, 1))
--> =1 3 4 7
print(trace("x == 1 and 3", 1, 2))
--> =1 3 7
print(trace("x == 1 and 3", 3, 1))
--> =1 3 4 7
print(trace("x == 1 or 3", 1, 2))
--> =1 3 4 7
print(trace("x == 1 or 3", 3, 1))
--> =1 3 7
print(trace("x == 1 and y == 2", 1, 2))
--> =1 3 4 7
print(trace("x == 1 and y == 2", 3, 1))
--> =1 3 4 7
print(trace("x == 1 or y == 2", 1, 2))
--> =1 3 4 7
print(trace("x == 1 or y == 2", 3, 1))
--> =1 3 4 7
print(trace("x and y == 2", 1, 2))
--> =1 3 4 7
print(trace("x and y == 2", 3, 1))
--> =1 3 4 7
print(trace("not x and 3", 1, 2))
--> =1 3 4 7
print(trace("not x and 3", 3, 1))
--> =1 3 4 7
