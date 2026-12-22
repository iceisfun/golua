-- Line attribution of the jumps that leave a branch or a loop body, matched
-- against reference Lua's line-hook traces. Such a jump is on the line of the
-- last token read before it, even when no instruction was emitted there.
local function trace(src, ...)
  local f, t = assert(load(src)), {}
  debug.sethook(function(_, l)
    if debug.getinfo(2, "S").source ~= src then return end
    t[#t + 1] = l
    if #t == 12 then error("enough") end -- some of the loops never end
  end, "l")
  pcall(f, ...)
  debug.sethook()
  return table.concat(t, " ")
end

-- A constant condition emits no test, so with an empty block the jump past the
-- other branches is all that is left of the branch.
print(trace("local u = ...\nif -3 then\nelseif u then\n  u = 1\nend\nreturn u", true))
--> =1 2 6
print(trace("local u = ...\nif 1 then\nelseif u then\n  u = 1\nend\nreturn u", true))
--> =1 2 6
print(trace("local u = ...\nif 'x' then\nelseif u then\n  u = 1\nend\nreturn u", true))
--> =1 2 6
print(trace("local u = ...\nif (2) then\nelseif u then\n  u = 1\nend\nreturn u", true))
--> =1 2 6
print(trace("local u = ...\nif 2.5 then\nelseif u then\n  u = 1\nend\nreturn u", true))
--> =1 2 6
print(trace("local u = ...\nif 1 and 2 then\nelseif u then\n  u = 1\nend\nreturn u", true))
--> =1 2 6
print(trace("local u = ...\nif true then\nelseif u then\n  u = 1\nend\nreturn u", true))
--> =1 2 6
print(trace("local u = ...\nif not nil then\nelseif u then\n  u = 1\nend\nreturn u", true))
--> =1 2 6
print(trace("local u = ...\nif 1 then\nelse\n  u = 1\nend\nreturn u", true))
--> =1 2 6
print(trace("local u = ...\nif u then\nelseif 'x' then\nelse\n  u = 1\nend\nreturn u", true))
--> =1 2 7
print(trace("local u = ...\nif true\nthen\n\nelse\n  u = 1\nend\nreturn u", true))
--> =1 3 8
print(trace("local u = ...\nif 1 then\n  ::a::\n\nelse\n  u = 1\nend\nreturn u", true))
--> =1 3 8

-- A block that is not empty jumps from its own last line, not from the 'if'.
print(trace("local u = ...\nif true then\n  u = 1\nelse\n  u = 2\nend\nreturn u", true))
--> =1 3 7
print(trace("local u = ...\nif u then\n  local a <const> = 1\nelse\n  u = 2\nend\nreturn u", true))
--> =1 2 3 7

-- A false condition is still tested, on its own line.
print(trace("local u = ...\nif\n  nil then\n  u = 1\nelse\n  u = 2\nend\nreturn u", true))
--> =1 3 6 8
print(trace("local u = ...\nif u then\nelseif false then\nend\nreturn u", true))
--> =1 2 5

-- A jump to a jump goes straight to the final target.
print(trace("local u = ...\nif u then\n  if u then\n    u = 1\n  else\n    u = 2\n  end\nelse\n  u = 3\nend\nreturn u", true))
--> =1 2 3 4 11
print(trace("local u = ...\nwhile u do break end\nif 1 then\nelse\n  u = 1\nend\nreturn u", true))
--> =1 2 7

-- Loops: an empty body jumps back from the 'do'.
print(trace("local u = ...\nwhile 1 do\nend", true))
--> =1 2 2 2 2 2 2 2 2 2 2 2
print(trace("local u = ...\nwhile true do\nend", true))
--> =1 2 2 2 2 2 2 2 2 2 2 2
print(trace("local u = ...\nwhile u do\nend", true))
--> =1 2 2 2 2 2 2 2 2 2 2 2
print(trace("local u = ...\nwhile u\ndo\nend", true))
--> =1 2 3 2 3 2 3 2 3 2 3 2
print(trace("local n = 0\nrepeat\n  n = n + 1\n  if n > 2 then return end\nuntil false", true))
--> =1 3 4 5 3 4 5 3 4
print(trace("local n = 0\nrepeat\n  n = n + 1\nuntil 1\nreturn n", true))
--> =1 3 5
