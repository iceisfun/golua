-- Functions for binary_chunk_compat_test.go. Each is dumped on its own, loaded,
-- and called without arguments; it must return a string. Together they contain
-- every instruction whose encoding or conventions differ between GoLua and
-- PUC-Rio Lua. The .txt files next to this one hold their dumps from other
-- implementations, so changing a function here requires new ones.

local function numfor()
  local s = ""
  for i = 1, 3 do s = s .. i end
  for i = 3, 1, -1 do s = s .. i end
  for i = 1, 2, 0.5 do s = s .. i .. "," end
  for i = 1, 0 do s = s .. "never" end
  for i = 1, 3 do if i == 2 then break end s = s .. i end
  return s
end

local function genfor()
  local log = {}
  local function iter(s, i) if i < s then return i + 1, i * 2 end end
  local closing = setmetatable({}, {__close = function() log[#log + 1] = "closed" end})
  for i, j in iter, 3, 0, closing do log[#log + 1] = i .. ":" .. j end
  for i in iter, 5, 0, closing do
    log[#log + 1] = i
    if i == 2 then break end
  end
  for _, v in ipairs{"x", "y"} do log[#log + 1] = v end
  log[#log + 1] = tostring(pcall(function() for i in iter, 3, 0, closing do error("e") end end))
  log[#log + 1] = tostring(pcall(function() for i in iter, 3, 0, 42 do end end))
  return table.concat(log, " ")
end

local function smallloops()  -- nothing but loops can tell the encoding here
  local a, b = 0, ""
  for i = 1, 4 do a = i end
  for k, v in ipairs{a, a} do b = b .. k .. v end
  return b
end

local function tables()
  local t = {1, 2, 3, x = 1, y = 2, [10] = "ten"}
  local e = {}
  local v = {select(2, "a", "b", "c", "d")}
  local big = {
    1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33,34,35,
    1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33,34,35,
    1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33,34,35,
    1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33,34,35,
    1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33,34,35,
    1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33,34,35,
    1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33,34,35,
    1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33,34,35,
    1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33,34,35,
    select(1, "p", "q")}
  local sum = 0
  for i = 1, 315 do sum = sum + big[i] * i end
  return table.concat({#t, t[10], t.x, t.y, #e, #v, v[3], #big, sum, big[316], big[317]}, " ")
end

local function arith()
  local log = {}
  local mt = {}
  local function name(v) return type(v) == "table" and "T" or math.type(v) .. v end
  for _, op in ipairs{"add", "sub", "mul", "div", "mod", "pow", "idiv", "band", "bor", "bxor", "shl", "shr"} do
    mt["__" .. op] = function(a, b) log[#log + 1] = op .. "(" .. name(a) .. "," .. name(b) .. ")" return op end
  end
  local t = setmetatable({}, mt)
  local n, f = 7, 2.5
  local r = {n + 1, n - 1, n * 2, n / 2, n % 4, n ^ 2, n // 2, n & 3, n | 8, n ~ 1, n << 2, n >> 1,
    1 + n, 100 - n, 2 * n, 14 / n, 30 % n, 2 ^ n, 30 // n, 3 & n, 8 | n, 1 ~ n, 2 << n, 1024 >> n,
    n + f, n - f, n * f, n / f, n % f, f ^ f, n // f, n + n, n - n, n & n, n | n, n ~ n, n << n, n >> n,
    n + 1.5, n * 1000, 1000 * n, 2 << -1, n << -1, n >> -1, 1 << (n - 8), n << 64, -n, ~n}
  local q = {t + 1, t - 1, t * 2, t / 2, t % 4, t ^ 2, t // 2, t & 3, t | 8, t ~ 1, t << 2, t >> 1,
    1 + t, 100 - t, 2 * t, 14 / t, 30 % t, 2 ^ t, 30 // t, 3 & t, 8 | t, 1 ~ t, 2 << t, 1024 >> t,
    t + 1.5, 1.5 * t, 1000 * t, t + t, t // t, t >> t, t << 300, 300 & t}
  local before = t
  local u = t << 3  -- the result must not go to the operand
  return table.concat(r, " ") .. " | " .. table.concat(q, " ") .. " | " .. table.concat(log, " ") ..
    " | " .. tostring(before == t) .. u
end

local function idivonly(a, b)  -- its MMBIN tag is ambiguous without the instruction before
  a, b = a or 17, b or 5
  return "" .. a // b .. (a & b) .. (a | b) .. (a ~ b) .. (a << b) .. (a >> b)
end

local function compare()
  local log = {}
  local function name(v) return type(v) == "table" and "T" or math.type(v) .. v end
  local t = setmetatable({}, {
    __lt = function(a, b) log[#log + 1] = "lt(" .. name(a) .. "," .. name(b) .. ")" return true end,
    __le = function(a, b) log[#log + 1] = "le(" .. name(a) .. "," .. name(b) .. ")" return false end,
  })
  local r = {t < 1, t <= 1, t > 1, t >= 1, 1 < t, 1 <= t, 1 > t, 1 >= t, t < t, t <= t, t == 1, t == "s", t ~= nil, t < 1.0, 2.0 >= t}
  local n, s = 3, "str"
  if n == 3 and s == "str" and not (n < 2) and n >= 3.0 and (n ~= 4 or s ~= "x") then r[#r + 1] = true end
  local v = n > 2 and s or t
  local w = (n > 5 and s) or (s == "x") or 5.5
  r[#r + 1] = v; r[#r + 1] = w; r[#r + 1] = n == 3.0; r[#r + 1] = not s
  for i = 1, #r do r[i] = tostring(r[i]) end
  return table.concat(r, " ") .. " " .. table.concat(log, " ")
end

local function methods()
  local o = {n = 5, a_field_name_that_is_longer_than_forty_characters = 6}
  function o:get(d) return self.n + (d or 0) end
  function o:a_method_name_that_is_longer_than_forty_characters(d) return self.n * d end
  o.another_field_name_that_is_longer_than_forty_characters = o.a_field_name_that_is_longer_than_forty_characters + 1
  a_global_name_that_is_longer_than_forty_characters = 8
  local g = a_global_name_that_is_longer_than_forty_characters
  a_global_name_that_is_longer_than_forty_characters = nil
  local x = {o = o}
  local empty = ""
  return table.concat({o:get(), o:get(2), x.o:a_method_name_that_is_longer_than_forty_characters(3),
    o.another_field_name_that_is_longer_than_forty_characters, g, ("%d"):format(3), #empty,
    tostring(a_global_name_that_is_longer_than_forty_characters)}, " ")
end

local function calls()
  local log = {}
  local function va(...)
    local a, b = ...
    log[#log + 1] = select("#", ...) .. tostring(a) .. tostring(b)
    return ...
  end
  local function tail(n, ...) if n == 0 then return va(...) end return tail(n - 1, n, ...) end
  local function counter()
    local n = 0
    return function() n = n + 1 return n end, function() return n end
  end
  local inc, get = counter()
  inc() inc()
  local function closetail(x) local f = function() return x end return va(f(), x) end
  local fns = {}
  for i = 1, 3 do local j = i * 10 fns[i] = function() j = j + 1 return j end end
  log[#log + 1] = fns[1]() + fns[2]() + fns[3]() + fns[1]()
  local p, q, r = va(1, nil, 3)
  log[#log + 1] = tostring(r) .. select("#", tail(3, "end")) .. get() .. closetail(4)
  local function noreturn(x) if x then return x end end
  log[#log + 1] = tostring((noreturn(false))) .. tostring(noreturn(1))
  return table.concat(log, " ")
end

local function latefunction()  -- the collector must spare the later variables
  local n = 0
  for i = 1, 20000 do
    local f, a, b = i, {i}, "s" .. i
    f = function() return a, b end
    local x, y = f()
    if x == a and y == b and type(a) == "table" and x[1] == i then n = n + 1 end
  end
  return n .. ""
end

local function scopes()
  local log = {}
  local function closer(n) return setmetatable({}, {__close = function(_, e) log[#log + 1] = n .. (e and "!" or "") end}) end
  local function f(early)
    local a <close> = closer("a")
    do local b <close> = closer("b") end
    if early then return "early" end
    local c <close> = closer("c")
    error("e", 0)
  end
  log[#log + 1] = f(true)
  log[#log + 1] = select(2, pcall(f))
  local i = 0
  ::again::
  i = i + 1
  local up = function() return i end
  if i < 3 then goto again end
  repeat local k = i i = i + 1 local g = function() return k end until g() > 4
  while true do local z = i i = i - 1 if z < 2 then goto done end end
  ::done::
  log[#log + 1] = i .. up()
  return table.concat(log, " ")
end

local function manyconstants()  -- constants that do not fit an operand
  local t = {}
  t = {k1=1,k2=1,k3=1,k4=1,k5=1,k6=1,k7=1,k8=1,k9=1,k10=1,k11=1,k12=1,k13=1,k14=1,k15=1,k16=1,k17=1,k18=1,
  k19=1,k20=1,k21=1,k22=1,k23=1,k24=1,k25=1,k26=1,k27=1,k28=1,k29=1,k30=1,k31=1,k32=1,k33=1,k34=1,k35=1,
  k36=1,k37=1,k38=1,k39=1,k40=1,k41=1,k42=1,k43=1,k44=1,k45=1,k46=1,k47=1,k48=1,k49=1,k50=1,k51=1,k52=1,
  k53=1,k54=1,k55=1,k56=1,k57=1,k58=1,k59=1,k60=1,k61=1,k62=1,k63=1,k64=1,k65=1,k66=1,k67=1,k68=1,k69=1,
  k70=1,k71=1,k72=1,k73=1,k74=1,k75=1,k76=1,k77=1,k78=1,k79=1,k80=1,k81=1,k82=1,k83=1,k84=1,k85=1,k86=1,
  k87=1,k88=1,k89=1,k90=1,k91=1,k92=1,k93=1,k94=1,k95=1,k96=1,k97=1,k98=1,k99=1,k100=1,k101=1,k102=1,
  k103=1,k104=1,k105=1,k106=1,k107=1,k108=1,k109=1,k110=1,k111=1,k112=1,k113=1,k114=1,k115=1,k116=1,
  k117=1,k118=1,k119=1,k120=1,k121=1,k122=1,k123=1,k124=1,k125=1,k126=1,k127=1,k128=1,k129=1,k130=1,
  k131=1,k132=1,k133=1,k134=1,k135=1,k136=1,k137=1,k138=1,k139=1,k140=1,k141=1,k142=1,k143=1,k144=1,
  k145=1,k146=1,k147=1,k148=1,k149=1,k150=1,k151=1,k152=1,k153=1,k154=1,k155=1,k156=1,k157=1,k158=1,
  k159=1,k160=1,k161=1,k162=1,k163=1,k164=1,k165=1,k166=1,k167=1,k168=1,k169=1,k170=1,k171=1,k172=1,
  k173=1,k174=1,k175=1,k176=1,k177=1,k178=1,k179=1,k180=1,k181=1,k182=1,k183=1,k184=1,k185=1,k186=1,
  k187=1,k188=1,k189=1,k190=1,k191=1,k192=1,k193=1,k194=1,k195=1,k196=1,k197=1,k198=1,k199=1,k200=1,
  k201=1,k202=1,k203=1,k204=1,k205=1,k206=1,k207=1,k208=1,k209=1,k210=1,k211=1,k212=1,k213=1,k214=1,
  k215=1,k216=1,k217=1,k218=1,k219=1,k220=1,k221=1,k222=1,k223=1,k224=1,k225=1,k226=1,k227=1,k228=1,
  k229=1,k230=1,k231=1,k232=1,k233=1,k234=1,k235=1,k236=1,k237=1,k238=1,k239=1,k240=1,k241=1,k242=1,
  k243=1,k244=1,k245=1,k246=1,k247=1,k248=1,k249=1,k250=1,k251=1,k252=1,k253=1,k254=1,k255=1,k256=1}
  t.late = 3
  t.method = function(self, x) return self.late + x end
  local n, s = 0, ("lit"):upper()
  for _ in pairs(t) do n = n + 1 end
  return n .. " " .. t:method(4) .. " " .. t.late * 7777 .. s .. tostring(t.late == "nope")
end

local function longlines()
  local x = 1  -- y is 128 lines on































































































































  local y = x + 1
  return "" .. y
end

local function plain(a) return a or "plain" end  -- means the same in every encoding

return {
  "numfor", numfor, "genfor", genfor, "smallloops", smallloops, "tables", tables, "arith", arith,
  "idivonly", idivonly, "compare", compare, "methods", methods, "calls", calls, "latefunction", latefunction, "scopes", scopes,
  "manyconstants", manyconstants, "longlines", longlines, "plain", plain,
}
