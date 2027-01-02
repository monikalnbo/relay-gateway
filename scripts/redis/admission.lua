-- 准入 Lua 脚本（原子执行 + 租约自愈 + 单令牌独立额度并发保护，禁止浮点）
-- KEYS[1]=rg:balance:{customer}
-- KEYS[2]=rg:inflight_z:{token}         (ZSET: request_id -> expire_unix)
-- KEYS[3]=rg:reserve:{customer}         (HASH: request_id -> estimated_micro)
-- KEYS[4]=rg:reserve_total:{customer}   (INT: 当前客户所有在途预估总额)
-- KEYS[5]=rg:sync_dirty:{customer}      (A2: "1" 表示同步异常，fail-closed)
-- KEYS[6]=rg:paused:global              (A3: "1" 表示全局暂停准入)
-- KEYS[7]=rg:reserve_z:{customer}       (ZSET: request_id -> expire_unix)
-- 可选（启用单令牌限额时传入）:
-- KEYS[8]=rg:tok_reserve:{token}        (HASH: request_id -> estimated_micro)
-- KEYS[9]=rg:tok_reserve_total:{token}  (INT: 该令牌当前在途预估总额)
-- KEYS[10]=rg:tok_reserve_z:{token}     (ZSET: request_id -> expire_unix)
--
-- ARGV[1]=request_id
-- ARGV[2]=estimated_micro   (整数 >= 0)
-- ARGV[3]=concurrency_max   (整数 > 0)
-- ARGV[4]=arrears_limit_micro (整数 >= 0)
-- ARGV[5]=now_unix          (整数秒)
-- ARGV[6]=lease_ttl_sec     (整数秒，默认 900)
-- ARGV[7]=token_remain_micro (整数；< 0 表示不限制单令牌总额，>= 0 表示该令牌剩余可用额度)
--
-- 返回值：1=放行, 0=余额不足(含令牌额度不足), -1=并发满, -2=在途预估超限(A1), -3=暂停(A2/A3), -4=余额未缓存, -5=重复请求ID

if redis.call('GET', KEYS[6]) == '1' then return -3 end
if redis.call('GET', KEYS[5]) == '1' then return -3 end

local now_ts = tonumber(ARGV[5]) or 0
local ttl = tonumber(ARGV[6]) or 900
if ttl <= 0 then ttl = 900 end

-- 清理超时未归还的僵尸在途槽位（防止 SIGKILL/崩溃永久占满并发与预估额度）
if now_ts > 0 then
  local expired_inf = redis.call('ZRANGEBYSCORE', KEYS[2], '-inf', now_ts)
  for _, rid in ipairs(expired_inf) do
    redis.call('ZREM', KEYS[2], rid)
  end
  local expired_res = redis.call('ZRANGEBYSCORE', KEYS[7], '-inf', now_ts)
  if #expired_res > 0 then
    local rt = tonumber(redis.call('GET', KEYS[4]) or '0')
    for _, rid in ipairs(expired_res) do
      local er = redis.call('HGET', KEYS[3], rid)
      if er then
        rt = rt - (tonumber(er) or 0)
        redis.call('HDEL', KEYS[3], rid)
      end
      redis.call('ZREM', KEYS[7], rid)
    end
    if rt < 0 then rt = 0 end
    redis.call('SET', KEYS[4], tostring(rt))
  end
  if #KEYS >= 10 then
    local exp_tok = redis.call('ZRANGEBYSCORE', KEYS[10], '-inf', now_ts)
    if #exp_tok > 0 then
      local trt = tonumber(redis.call('GET', KEYS[9]) or '0')
      for _, rid in ipairs(exp_tok) do
        local er = redis.call('HGET', KEYS[8], rid)
        if er then
          trt = trt - (tonumber(er) or 0)
          redis.call('HDEL', KEYS[8], rid)
        end
        redis.call('ZREM', KEYS[10], rid)
      end
      if trt < 0 then trt = 0 end
      redis.call('SET', KEYS[9], tostring(trt))
    end
  end
end

local raw_bal = redis.call('GET', KEYS[1])
if not raw_bal then return -4 end
local balance = tonumber(raw_bal)
if not balance then return -4 end
if balance < 0 then return 0 end

local tok_remain = tonumber(ARGV[7] or '-1') or -1
if tok_remain == 0 then
  -- 若令牌独立额度已归零（<=0 由调用前预检查或此处兜底）
  if (tonumber(ARGV[2]) or 0) > 0 then return 0 end
end

local inflight = redis.call('ZCARD', KEYS[2])
local max_conc = tonumber(ARGV[3]) or 1
if inflight >= max_conc then return -1 end

local req_id = ARGV[1]
if redis.call('HEXISTS', KEYS[3], req_id) == 1 then return -5 end

local est = tonumber(ARGV[2]) or 0
if est < 0 then est = 0 end
local reserved = tonumber(redis.call('GET', KEYS[4]) or '0')
local arrears_limit = tonumber(ARGV[4]) or 0

if reserved > 0 and (balance - (reserved + est)) < (-arrears_limit) then
  return -2
end

if #KEYS >= 10 and tok_remain >= 0 then
  local tok_reserved = tonumber(redis.call('GET', KEYS[9]) or '0')
  if tok_reserved > 0 and (tok_reserved + est) > tok_remain then
    return -2
  end
end

local exp_ts = now_ts + ttl
redis.call('ZADD', KEYS[2], exp_ts, req_id)
redis.call('ZADD', KEYS[7], exp_ts, req_id)
redis.call('HSET', KEYS[3], req_id, tostring(est))
redis.call('INCRBY', KEYS[4], est)
if #KEYS >= 10 and tok_remain >= 0 then
  redis.call('ZADD', KEYS[10], exp_ts, req_id)
  redis.call('HSET', KEYS[8], req_id, tostring(est))
  redis.call('INCRBY', KEYS[9], est)
end
return 1
