-- Line events around the store of a value that spans lines, matched against
-- reference Lua's line-hook traces: the store and the nil padding of missing
-- values follow the last value, so they are on its last line.
local function trace(stmt)
  local src = "local p, t = ...\nlocal U, V\nreturn (function() local a, b = 1, 2 p()\n" ..
    "do local x <close> = nil " .. stmt .. " end\nlocal w = 1 end)()"
  local f, r = assert(load(src, "=src")), {}
  debug.sethook(function(_, l)
    if debug.getinfo(2, "S").short_src == "src" then r[#r + 1] = l end
  end, "l")
  f(function() return 1 end, {})
  debug.sethook()
  return table.concat(r, " ")
end

print(trace("U = a==1 and not\nb"))
--> =1 2 6 3 4 5 6
print(trace("U = a==1 or\n2"))
--> =1 2 6 3 4 5 6
print(trace("U = not p(1,\n2)"))
--> =1 2 6 3 4 5 4 5 6
print(trace("U = p(1,\n2)"))
--> =1 2 6 3 4 5 4 5 6
print(trace("U, V = 1, a ==\nb"))
--> =1 2 6 3 4 5 6
print(trace("U, V = a ==\nb"))
--> =1 2 6 3 4 5 6
print(trace("t.x, U = 1, not\nb"))
--> =1 2 6 3 4 5 6
print(trace("a, G = b, a ==\n2"))
--> =1 2 6 3 4 5 6
print(trace("local c, d, e = a, b ==\n2"))
--> =1 2 6 3 4 5 6
print(trace("a, b, U = 1, b ==\n2"))
--> =1 2 6 3 4 5 6
print(trace("a = p(1,\n2)"))
--> =1 2 6 3 4 5 4 5 6
print(trace("a = t.x or p(1,\n2)"))
--> =1 2 6 3 4 5 4 5 6
print(trace("a = {b,\n2}"))
--> =1 2 6 3 4 5 6
print(trace("a = ('x'):rep(1,\n'')"))
--> =1 2 6 3 4 5 4 5 6
print(trace("local _ENV = t G = a ==\nb"))
--> =1 2 6 3 4 5 6
