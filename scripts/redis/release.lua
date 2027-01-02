-- 释放准入占位 Lua 脚本（未输出/首字节前错误/拒绝时调用，不扣余额，按 request_id 幂等）
-- KEYS[1]=rg:inflight_z:{token}
-- KEYS[2]=rg:reserve:{customer}
-- KEYS[3]=rg:reserve_total:{customer}
-- KEYS[4]=rg:reserve_z:{customer}
-- 可选:
-- KEYS[5]=rg:tok_reserve:{token}
-- KEYS[6]=rg:tok_reserve_total:{token}
-- KEYS[7]=rg:tok_reserve_z:{token}
--
-- ARGV[1]=request_id
--
-- 返回值：1=已释放，0=无对应占位

local req_id = ARGV[1]
local removed = 0
local est_raw = redis.call('HGET', KEYS[2], req_id)
if est_raw then
  local est = tonumber(est_raw) or 0
  redis.call('HDEL', KEYS[2], req_id)
  local rt = tonumber(redis.call('GET', KEYS[3]) or '0')
  local next_rt = rt - est
  if next_rt < 0 then next_rt = 0 end
  redis.call('SET', KEYS[3], tostring(next_rt))
  removed = 1
end
if redis.call('ZREM', KEYS[1], req_id) == 1 then
  removed = 1
end
redis.call('ZREM', KEYS[4], req_id)

if #KEYS >= 7 then
  local tok_est = redis.call('HGET', KEYS[5], req_id)
  if tok_est then
    local te = tonumber(tok_est) or 0
    redis.call('HDEL', KEYS[5], req_id)
    local trt = tonumber(redis.call('GET', KEYS[6]) or '0')
    local next_trt = trt - te
    if next_trt < 0 then next_trt = 0 end
    redis.call('SET', KEYS[6], tostring(next_trt))
  end
  redis.call('ZREM', KEYS[7], req_id)
end
return removed
