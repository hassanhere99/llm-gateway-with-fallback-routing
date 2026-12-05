-- Subtract already-spent tokens from a TPM bucket without checking capacity.
--
-- KEYS[1] rl:{team}:tpm
-- ARGV[1] tpm limit  ARGV[2] tokens to subtract  ARGV[3] key TTL in ms
--
-- The bucket may go negative, which throttles the team's next requests, but never below
-- -limit: one huge response must not lock a team out for more than about a minute extra.
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)

local limit = tonumber(ARGV[1])
local d = redis.call('HMGET', KEYS[1], 'tokens', 'ts')
local tokens = tonumber(d[1])
local ts = tonumber(d[2])
if tokens == nil or ts == nil then
  tokens = limit
else
  local elapsed = now - ts
  if elapsed > 0 then
    tokens = tokens + elapsed * limit / 60000
  end
  if tokens > limit then
    tokens = limit
  end
end

tokens = tokens - tonumber(ARGV[2])
if tokens < -limit then
  tokens = -limit
end
redis.call('HSET', KEYS[1], 'tokens', tokens, 'ts', now)
redis.call('PEXPIRE', KEYS[1], tonumber(ARGV[3]))
return math.floor(tokens)
