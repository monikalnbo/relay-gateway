-- 结算后扣实时余额 Lua 脚本（PG 先落账成功后调用，幂等，禁止浮点）
-- KEYS[1]=rg:balance:{customer}
-- KEYS[2]=rg:inflight_z:{token}
-- KEYS[3]=rg:reserve:{customer}
-- KEYS[4]=rg:reserve_total:{customer}
-- KEYS[5]=rg:settled:{request_id}
-- KEYS[6]=rg:reserve_z:{customer}
-- 可选:
-- KEYS[7]=rg:tok_reserve:{token}
-- KEYS[8]=rg:tok_reserve_total:{token}
-- KEYS[9]=rg:tok_reserve_z:{token}
--
-- ARGV[1]=request_id
-- ARGV[2]=cost_micro       (整数 >= 0)
-- ARGV[3]=settled_ttl_sec  (整数 > 0，幂等键 TTL)
--
-- 返回值：{applied (1=本次扣减, 0=重复已忽略), after_balance}

local req_id = ARGV[1]
local cost = tonumber(ARGV[2]) or 0
if cost < 0 then cost = 0 end
local ttl = tonumber(ARGV[3]) or 86400

if redis.call('EXISTS', KEYS[5]) == 1 then
  local cur = tonumber(redis.call('GET', KEYS[1]) or '0')
  return {0, cur}
end

local est_raw = redis.call('HGET', KEYS[3], req_id)
if est_raw then
  local est = tonumber(est_raw) or 0
  redis.call('HDEL', KEYS[3], req_id)
  local rt = tonumber(redis.call('GET', KEYS[4]) or '0')
  local next_rt = rt - est
  if next_rt < 0 then next_rt = 0 end
  redis.call('SET', KEYS[4], tostring(next_rt))
end
redis.call('ZREM', KEYS[2], req_id)
redis.call('ZREM', KEYS[6], req_id)

if #KEYS >= 9 then
  local tok_est = redis.call('HGET', KEYS[7], req_id)
  if tok_est then
    local te = tonumber(tok_est) or 0
    redis.call('HDEL', KEYS[7], req_id)
    local trt = tonumber(redis.call('GET', KEYS[8]) or '0')
    local next_trt = trt - te
    if next_trt < 0 then next_trt = 0 end
    redis.call('SET', KEYS[8], tostring(next_trt))
  end
  redis.call('ZREM', KEYS[9], req_id)
end

local after = redis.call('DECRBY', KEYS[1], cost)
redis.call('SET', KEYS[5], '1', 'EX', ttl)
return {1, after}
