-- Line events around `if cond then break end` and repeated `not`, matched
-- against reference Lua's line-hook traces.
local function trace(src, ...)
  local f, t = assert(load(src)), {}
  debug.sethook(function(_, l)
    if debug.getinfo(2, "S").source == src then t[#t + 1] = l end
  end, "l")
  local r = f(...)
  debug.sethook()
  return table.concat(t, " ") .. " -> " .. tostring(r)
end

-- When the condition is false, control falls through to the statement after the
-- `if`, even if that is a jump as well.
print(trace("local u = ...\nwhile 1 do\n  if u then break end\n  break\nend\nreturn u"))
--> =1 3 4 6 -> nil
print(trace("local u = ...\nwhile 1 do\n  if u then break end\n  goto e\nend\n::e::\nreturn u"))
--> =1 3 4 7 -> nil
print(trace("local u = ...\nwhile 1 do\n  if u then break; else\n  break end\nend\nreturn u"))
--> =1 3 4 6 -> nil
print(trace("local u = ...\nwhile not u do\n  u = 1\n  if u == 2 then break end\nend\nreturn u"))
--> =1 2 3 4 2 6 -> 1
print(trace("local u = ...\nwhile 1 do\n  if u then break end\n  break\nend\nreturn u", true))
--> =1 3 6 -> true

-- With and/or, that holds for the last operand only: the jumps of the others
-- go straight to the final target.
print(trace("local u = ...\nwhile 1 do\n  if u and\n    u then break end\n  break\nend\nreturn u"))
--> =1 3 7 -> nil
print(trace("local u = ...\nwhile 1 do\n  if not u and\n    u then break end\n  break\nend\nreturn u"))
--> =1 3 4 5 7 -> nil
print(trace("local u = ...\nwhile 1 do\n  if u or\n    u then break end\n  break\nend\nreturn u"))
--> =1 3 4 5 7 -> nil
print(trace("local u = ...\nwhile 1 do\n  if u and\n    1 then break end\n  break\nend\nreturn u"))
--> =1 3 7 -> nil

-- A block of a goto, or of more than a break, gets no such treatment.
print(trace("local u = ...\nif u then goto a end\ngoto b\n::a::\nu = 1\n::b::\nreturn u"))
--> =1 2 7 -> nil
print(trace("local u = ...\nwhile 1 do\n  if u then ; break end\n  break\nend\nreturn u"))
--> =1 3 6 -> nil

-- Of the `not`s around an operand only the outermost becomes part of the test.
print(trace("local u = ...\nif not (not u)\nand u\nthen u = 2 end\nreturn u", 1))
--> =1 2 3 4 5 -> 2
print(trace("local u = ...\nif not (\nnot u\n) then\nu = 2 end\nreturn u", 1))
--> =1 3 4 5 6 -> 2
print(trace("local u = ...\nif not (\nnot (\nnot u\n)\n) then\nu = 2 end\nreturn u", 1))
--> =1 4 5 6 8 -> 1
print(trace("local u = ...\nif not (\nnot (1 and\nu\n)\n) then\nu = 2 end\nreturn u", 1))
--> =1 5 6 7 8 -> 2
print(trace("local u = ...\nif not (\nnot (u ==\n1\n)\n) then\nu = 2 end\nreturn u", 1))
--> =1 4 7 8 -> 2
