-- Add a signed delta (actual - estimate) to a team's month spend.
--
-- KEYS[1] spend:{team}:{YYYY-MM}
-- ARGV[1] delta (micro-USD, may be negative)
--
-- A missing key (Redis was flushed or the key expired mid-request) is left missing:
-- INCRBY would create it holding only this delta and no TTL. The next reserve re-seeds
-- it from Postgres, which will include this request once the ledger has flushed.
if redis.call('EXISTS', KEYS[1]) == 0 then
  return nil
end
return redis.call('INCRBY', KEYS[1], ARGV[1])
