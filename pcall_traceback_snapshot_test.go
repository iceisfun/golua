package golua_test

import "testing"

// pcall skips the call-stack snapshot it would only throw away. A traceback
// taken afterwards, or by a <close> handler during the unwind, is unaffected.
func TestPcallDeepErrors(t *testing.T) {
	runLuaSource(t, `
local function deep(d, f) if d == 0 then return f() end return (deep(d - 1, f)) end
deep(300, function()
  for i = 1, 100 do
    local ok, e = pcall(error, i)
    assert(not ok and e == i)
    ok, e = pcall(function() local x <close> = setmetatable({}, {__close = function() end}); error(i) end)
    assert(not ok and e == i)
  end
end)
local function nest(d) if d == 0 then error("x", 0) end local _, e = pcall(nest, d - 1) error(e, 0) end
local ok, e = pcall(nest, 150)
assert(not ok and e == "x")
`, "pcall_deep")
}
