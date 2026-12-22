-- Subtracting a parenthesized integer zero from negative zero.
--
-- Reference Lua compiles "x - n" with a small integer literal n as "x + (-n)",
-- and -0.0 + 0 is +0.0. golua does the same for a bare literal, but not for a
-- parenthesized one: it subtracts, and (-0.0) - 0 is -0.0 in IEEE 754.

print(string.format("%.17g", ((-0.0)) - (0)))
--> golua:     -0
--> lua5.5.0:   0

-- Without the parentheses, both use the addition:
print(string.format("%.17g", (-0.0) - 0))
--> both:      0

-- Other signed zeros are identical on both:
local z = 0.0
print(string.format("%.17g", -z))
--> both:      -0
