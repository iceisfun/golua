-- string.format conversions that are written without fmt, gsub's copying of
-- unmatched and unchanged text, and searches for a pattern with a fixed first
-- byte.

local f = string.format
print(f("[%d][%5d][%05d][%05d][%2d]", -7, -42, -42, 42, 12345))
--> =[-7][  -42][-0042][00042][12345]
print(f("[%x][%X][%04x][%8X][%05x]", 255, 255, 10, 48879, -1))
--> =[ff][FF][000a][    BEEF][ffffffffffffffff]
print(f("[%f][%.2f][%.0f][%.3f]", 1.5, -0.0, 2.5, "10"))
--> =[1.500000][-0.00][2][10.000]
print(f("[%-6s][%6s][%.2s][%-6.1s]", "ab", "ab", "abc", "xyz"))
--> =[ab    ][    ab][ab][x     ]

print(1 .. "|" .. -2.0 .. "|" .. 1e100 .. "|" .. math.mininteger)
--> =1|-2.0|1e+100|-9223372036854775808
print(tostring(tonumber("0x1F")), tonumber("Infinity"), tonumber("-NaN"), tonumber("in"))
--> =31	nil	nil	nil

print(("a.b.c"):gsub("%.", "%0"))
--> =a.b.c	2
print(("hello world"):gsub("o", "0"))
--> =hell0 w0rld	2
print(("k=v; x=y"):gsub("(%w)=(%w)", "%2=%1"))
--> =v=k; y=x	2
print(("abc"):gsub("b", "%1%1"))
--> =abbc	1
print(("aaa"):gsub("a", {a = false}))
--> =aaa	3
print(("xaxbx"):gsub("x", function() return nil end, 2))
--> =xaxbx	2
print(("path/to/x"):gsub("/", "\\", 1))
--> =path\to/x	1

print(("--a1--a22"):find("a%d+"))
--> =3	4
print(("zzzz"):find("a%d+"))
--> =nil
print(("x]a*b"):find("]a*"))
--> =2	3
local got = {}
for k, v in ("a=1, b=2"):gmatch("=(%d)()") do got[#got + 1] = k .. ":" .. v end
print(table.concat(got, " "))
--> =1:4 2:9
print(("a1b2c3"):match("[^%a]", 3), ("a-b]"):match("[]%-]+", 3))
--> =2	]
