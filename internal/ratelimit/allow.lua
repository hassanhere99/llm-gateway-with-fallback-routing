-- Atomically check and consume the RPM and TPM token buckets of one team.
--
-- KEYS[1] rl:{team}:rpm   KEYS[2] rl:{team}:tpm
-- ARGV[1] rpm limit  ARGV[2] tpm limit  ARGV[3] tpm cost  ARGV[4] key TTL in ms
--
-- Returns {status, retry_after_ms, rpm_remaining, tpm_remaining}
-- status: 0 allowed, 1 RPM exhausted, 2 TPM exhausted. Nothing is consumed unless 0.
--
-- Time comes from the Redis server so gateway instances with skewed clocks agree.
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)

-- A bucket refills continuously at limit/60000 tokens per ms, capped at the limit.
-- A missing key (new team, or idle long enough to expire) is a full bucket.
local function refilled(key, limit)
  local d = redis.call('HMGET', key, 'tokens', 'ts')
  local tokens = tonumber(d[1])
  local ts = tonumber(d[2])
  if tokens == nil or ts == nil then
    return limit
  end
  local elapsed = now - ts
  if elapsed > 0 then
    tokens = tokens + elapsed * limit / 60000
  end
  if tokens > limit then
    tokens = limit
  end
  return tokens
end

local function wait_ms(have, need, limit)
  return math.ceil((need - have) * 60000 / limit)
end

local rpm_limit = tonumber(ARGV[1])
local tpm_limit = tonumber(ARGV[2])
local cost = tonumber(ARGV[3])
local ttl = tonumber(ARGV[4])

local rpm = refilled(KEYS[1], rpm_limit)
local tpm = refilled(KEYS[2], tpm_limit)

local wait_rpm = 0
local wait_tpm = 0
if rpm < 1 then
  wait_rpm = wait_ms(rpm, 1, rpm_limit)
end
if tpm < cost then
  wait_tpm = wait_ms(tpm, cost, tpm_limit)
end

if wait_rpm > 0 or wait_tpm > 0 then
  -- When both are short, report the one that takes longer: the client has to wait for both.
  if wait_tpm > wait_rpm then
    return {2, wait_tpm, math.floor(rpm), math.floor(tpm)}
  end
  return {1, wait_rpm, math.floor(rpm), math.floor(tpm)}
end

rpm = rpm - 1
tpm = tpm - cost
redis.call('HSET', KEYS[1], 'tokens', rpm, 'ts', now)
redis.call('HSET', KEYS[2], 'tokens', tpm, 'ts', now)
redis.call('PEXPIRE', KEYS[1], ttl)
redis.call('PEXPIRE', KEYS[2], ttl)
return {0, 0, math.floor(rpm), math.floor(tpm)}
