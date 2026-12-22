-- The line reported for indexing a nil value, matched against reference Lua. An
-- index is loaded at the ')' that closes it or at the end of the right operand of
-- and/or; otherwise when the operator after it has been read.
local function line(src)
  local f = assert(load("local o, a = {}, 1\n" .. src, "=src"))
  local _, err = pcall(f)
  return (err:match("^src:(%d+): attempt to index a nil value %(field 'cfg'%)"))
end

print(line("local z = (a == 1 and\no.cfg.name)\n\n== 'x'"))
--> =3
print(line("local z = (a == 1 and\no.cfg[1])\n\n+ 1"))
--> =3
print(line("local z = (a == 1 and\no.cfg[a])\n\n< 3"))
--> =3
print(line("local z = (a == 1 and\no.cfg.name)\n\n* a"))
--> =3
print(line("local z = (a == 2 or\no.cfg.name)\n\n- 1"))
--> =3
print(line("local z = (a and\no.cfg.name\n)\n\n== 'x'"))
--> =3
print(line("local z = (a == 1 and\n(o.cfg.name\n)\n)\n\n+ 3"))
--> =4
print(line("local z = (o.cfg.name\n)\n\n== 'x'"))
--> =3
print(line("local z = o.cfg.name\n\n== 'x'"))
--> =4
print(line("local z = -(o.cfg.name\n)"))
--> =3
print(line("local z = {(o.cfg.name\n)\n}"))
--> =3
print(line("local z = (o.cfg.name\n)\n.x"))
--> =3
print(line("local z = o.cfg.name\nand a"))
--> =3
print(line("local z = a and o.cfg.name\nor a"))
--> =2
print(line("local z = (o.cfg.name\n)\nor a"))
--> =3
print(line("local z = not o.cfg.name\nor a"))
--> =2
print(line("if o.cfg.name\nor a then end"))
--> =3
print(line("if (o.cfg.name\n)\nand a then end"))
--> =3
