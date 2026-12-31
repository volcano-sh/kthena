-- Cancels job KEYS[1] of tenant ARGV[1] and answers its new status, so a retry changes nothing.
local job = redis.call('HMGET', KEYS[1], 'tenant', 'status', 'input_file_id')
if job[1] ~= ARGV[1] then
  return 'NOT_FOUND'
end
local now = redis.call('TIME')[1]
-- A batch that never ran leaves the queue KEYS[2], lets go of its input and is cancelled at once.
if job[2] == 'validating' then
  redis.call('ZREM', KEYS[2], ARGV[2])
  -- It can no longer expire, so it also leaves the expiry index KEYS[3].
  redis.call('ZREM', KEYS[3], ARGV[2])
  redis.call('SREM', ARGV[3] .. 'fileref:' .. job[3], ARGV[2])
  redis.call('HSET', KEYS[1], 'status', 'cancelled', 'cancelling_at', now, 'cancelled_at', now)
  return 'cancelled'
end
-- One that ran is cancelling until a run ends it.
if job[2] == 'in_progress' then
  redis.call('HSET', KEYS[1], 'status', 'cancelling', 'cancelling_at', now)
  return 'cancelling'
end
return job[2]
