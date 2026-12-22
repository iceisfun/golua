-- Line events around boolean values, matched against reference Lua's line-hook
-- traces: both outcomes of a comparison that is an operand of an operator on
-- another line, and and/or chains whose result may be an operand or a boolean.
local function trace(src, ...)
  local f, t = assert(load(src)), {}
  debug.sethook(function(_, l)
    if debug.getinfo(2, "S").source == src then t[#t + 1] = l end
  end, "l")
  f(...)
  debug.sethook()
  return table.concat(t, " ")
end

local function both(src)
  return trace("local a, b = ...\n" .. src, 1, 2) .. " | " ..
    trace("local a, b = ...\n" .. src, 2, 2)
end

print(both("local z = (a == 2)\n==\nb"))
--> =1 2 3 4 | 1 2 3 4
print(both("local z = (a < 2)\n~=\nb"))
--> =1 2 3 4 | 1 2 3 4
print(both("local z = (a == 2 and b)\n==\nb"))
--> =1 2 3 4 | 1 2 3 4
print(both("local z = (a == 1 or b == 2\n)\nlocal y"))
--> =1 2 3 4 | 1 2 3 4
print(both("local z = not\na\nor\nb"))
--> =1 4 5 | 1 4 5
print(both("local z = not not b\nor true"))
--> =1 2 3 | 1 2 3
print(both("local z = not 1\n==\nb"))
--> =1 4 | 1 4
print(both("if not (not\na\n)\nthen b = 1 end"))
--> =1 3 4 5 | 1 3 4 5

-- The value is followed by a jump, whose line is seen only if the value does
-- not itself end in a jump.
local function loop(value, a)
  return trace("local a, b, c = ...\nwhile true do\nlocal v = " .. value ..
    "\nif true then break end\nend", a, 1, 2)
end

print(loop("a and b==1 and c", false))
--> =1 3 5
print(loop("a and b==1 and c", 1))
--> =1 3 5
print(loop("a or b==1 or c", false))
--> =1 3 4 5
print(loop("a or b==1 or c", 1))
--> =1 3 5
print(loop("a and not b and c", false))
--> =1 3 5
print(loop("a and not b and c", 1))
--> =1 3 4 5
print(loop("a or not b or c", false))
--> =1 3 5
print(loop("a or not b or c", 1))
--> =1 3 5
print(loop("not 1 and a", false))
--> =1 3 5
print(loop("not 1 and a", 1))
--> =1 3 5
print(loop("not nil or a", false))
--> =1 3 5
print(loop("not nil or a", 1))
--> =1 3 5
print(loop("not nil and b==1 and c", false))
--> =1 3 5
print(loop("not nil and b==1 and c", 1))
--> =1 3 5
print(loop("not (a and b) and c", false))
--> =1 3 5
print(loop("not (a and b) and c", 1))
--> =1 3 4 5
print(loop("(a or b==2) and c", false))
--> =1 3 4 5
print(loop("(a or b==2) and c", 1))
--> =1 3 5
print(loop("a and (b==1 or c)", false))
--> =1 3 5
print(loop("a and (b==1 or c)", 1))
--> =1 3 4 5
print(loop("not not a and c", false))
--> =1 3 4 5
print(loop("not not a and c", 1))
--> =1 3 5
print(loop("not (a and nil) or c", false))
--> =1 3 4 5
print(loop("not (a and nil) or c", 1))
--> =1 3 5
