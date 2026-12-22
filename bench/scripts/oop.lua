-- Method calls through one and two levels of class inheritance.
local Account = {}
Account.__index = Account

function Account.new(balance)
    return setmetatable({ balance = balance, count = 0 }, Account)
end

function Account:deposit(v)
    self.balance = self.balance + v
    self.count = self.count + 1
end

function Account:withdraw(v)
    if v > self.balance then
        return false
    end
    self.balance = self.balance - v
    return true
end

function Account:get()
    return self.balance
end

local Savings = setmetatable({}, { __index = Account })
Savings.__index = Savings

function Savings.new(balance, rate)
    local s = setmetatable(Account.new(balance), Savings)
    s.rate = rate
    return s
end

function Savings:interest()
    return self:get() * self.rate
end

local a, s = Account.new(100), Savings.new(1000, 0.5)
local sum = 0
for i = 1, 30000 do
    a:deposit(i % 7)
    s:deposit(3)
    if a:withdraw(5) then
        sum = sum + a:get()
    end
    sum = sum + s:interest()
end
assert(sum > 0)
