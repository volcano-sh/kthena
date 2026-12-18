-- Hands job KEYS[1] of the run with fence ARGV[1] back to the queue KEYS[2] at its old place.
local job = redis.call('HMGET', KEYS[1], 'fence', 'status', 'created_at', 'attempts')
if job[1] ~= ARGV[1] then
  -- A retry finds the batch queued already.
  if job[1] == '' and redis.call('ZSCORE', KEYS[2], ARGV[2]) then
    return 'OK'
  end
  return 'NOT_OWNER'
end
if job[2] ~= 'validating' and job[2] ~= 'in_progress' and job[2] ~= 'cancelling' and job[2] ~= 'finalizing' then
  return 'STATUS_CHANGED'
end
-- A run that was only stopped did not fail, so its attempt is given back.
if (tonumber(job[4]) or 0) > 0 then
  redis.call('HINCRBY', KEYS[1], 'attempts', -1)
end
redis.call('HSET', KEYS[1], 'holder', '', 'fence', '')
redis.call('ZADD', KEYS[2], job[3], ARGV[2])
-- The lease in KEYS[3] ends with the run.
redis.call('ZREM', KEYS[3], ARGV[2])
return 'OK'
