-- 结算后扣实时余额（PG 先落账成功后调用）。KEYS[1]=balance:{customer} KEYS[2]=inflight:{token}
-- ARGV[1]=费用微元(整数)。返回扣后余额，可为负（欠费，下轮准入拦截）。
local after = redis.call('DECRBY', KEYS[1], tonumber(ARGV[1]))
local inflight = tonumber(redis.call('GET', KEYS[2]) or '0')
if inflight > 0 then redis.call('DECR', KEYS[2]) end
return after
