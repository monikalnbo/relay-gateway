-- 准入：余额 >= 0 且并发未满才放行。KEYS[1]=balance:{customer} KEYS[2]=inflight:{token}
-- ARGV[1]=并发上限。返回 1 放行，0 余额不足(欠费)，-1 并发满。
local balance = tonumber(redis.call('GET', KEYS[1]) or '0')
if balance < 0 then return 0 end
local inflight = tonumber(redis.call('GET', KEYS[2]) or '0')
if inflight >= tonumber(ARGV[1]) then return -1 end
redis.call('INCR', KEYS[2])
return 1
