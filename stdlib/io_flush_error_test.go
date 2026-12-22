package stdlib

import (
	"os"
	"testing"

	"github.com/iceisfun/golua/v2/vm"
)

// Buffered data that cannot be written is lost, so whichever call finds out has
// to say so, with the (nil, message, errno) triple. It is said once: the
// buffer is dropped with it, and a later close has nothing left to report.
func TestFileFlushErrorsAreReportedOnce(t *testing.T) {
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("no /dev/full on this system")
	}
	p := vm.NewFullIoProvider(t.TempDir())
	p.AllowRoot("/dev")
	v := vm.New()
	v.SetIoProvider(p)
	Open(v)
	proto, err := compileTestLua(`
local function pending(mode)
  local f = assert(io.open("/dev/full", mode or "w"))
  assert(f:write("a"))
  return f
end
local function full(what, ...)
  local r, msg, errno = ...
  if select("#", ...) ~= 3 or r ~= nil or msg ~= "No space left on device" or errno ~= 28 then
    error(what .. " returned " .. table.concat({tostring(r), tostring(msg), tostring(errno)}, ", "), 2)
  end
end

full("close", pending():close())
full("io.close(f)", io.close(pending()))

local out = io.output()
io.output(pending()); full("io.close()", io.close())
io.output(pending()); full("io.flush()", io.flush()); assert(io.close())
io.output(out)

for what, op in pairs{
  flush = function(f) return f:flush() end,
  seek = function(f) return f:seek("set", 0) end,
  tell = function(f) return f:seek() end,
  no = function(f) return f:setvbuf("no") end,
  line = function(f) return f:setvbuf("line") end,
  full = function(f) return f:setvbuf("full", 100) end,
} do
  local f = pending(); full(what, op(f))
  assert(f:close(), what .. ": close reported the same error again")
end

-- A write or read that reports the error does not leave it for the close.
local f = pending()
local r, msg, errno = f:write(("x"):rep(100000))
assert(r == nil and errno == 28)
assert(f:write("b"))
full("close after a new write", f:close())
f = pending("r+"); full("read", f:read(1)); assert(f:close())

f = pending(); f:close()
assert(io.type(f) == "closed file")
`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.Run(proto); err != nil {
		t.Fatal(err)
	}
}
