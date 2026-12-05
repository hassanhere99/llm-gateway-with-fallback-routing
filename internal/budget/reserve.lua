-- Atomically check a team's month-to-date spend against its budget and reserve the
-- estimated cost of one request.
--
-- KEYS[1] spend:{team}:{YYYY-MM}
-- ARGV[1] budget (micro-USD)  ARGV[2] estimate (micro-USD)
--
-- Returns {status, spend}
-- status: 0 reserved (spend is the new total), 1 over budget (spend is unchanged),
--         2 key missing (nothing done; the caller seeds it from Postgres and retries).
--
-- Lua numbers are doubles: exact up to 2^53 micro-USD (9e9 USD), far above the
-- numeric(12,4) budget column's 1e8 USD ceiling. A saturated estimate rounds, but it is
-- also far above any budget, so it is rejected either way.
local cur = redis.call('GET', KEYS[1])
if not cur then
  return {2, 0}
end
local spend = tonumber(cur)
if spend + tonumber(ARGV[2]) > tonumber(ARGV[1]) then
  return {1, spend}
end
return {0, redis.call('INCRBY', KEYS[1], ARGV[2])}
