-- Requeues in KEYS[2] the batches whose lease in KEYS[1] ran out, and answers how many.
local time = redis.call('TIME')
local now = time[1] * 1000 + math.floor(time[2] / 1000)
local taken = 0
-- Only claimed batches are in KEYS[1], a few per replica, so the scan is short.
for _, id in ipairs(redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', now)) do
  local job = ARGV[1] .. 'job:' .. id
  local status = redis.call('HGET', job, 'status')
  if status == 'in_progress' or status == 'cancelling' or status == 'finalizing' then
    -- Without its fence the old run can write nothing more.
    redis.call('HSET', job, 'holder', '', 'fence', '')
    -- The batch keeps its place in the queue.
    redis.call('ZADD', KEYS[2], redis.call('HGET', job, 'created_at'), id)
    taken = taken + 1
  end
  redis.call('ZREM', KEYS[1], id)
end
-- It also expires the batches in KEYS[3] that never ran and whose window is over, 100 in one scan.
for _, id in ipairs(redis.call('ZRANGEBYSCORE', KEYS[3], '-inf', time[1], 'LIMIT', 0, 100)) do
  redis.call('ZREM', KEYS[3], id)
  local job = ARGV[1] .. 'job:' .. id
  local found = redis.call('HMGET', job, 'status', 'input_file_id')
  -- An older replica that cancels a batch leaves it here, so only one that still waits expires.
  if found[1] == 'validating' then
    redis.call('ZREM', KEYS[2], id)
    redis.call('HSET', job, 'status', 'expired', 'expired_at', time[1])
    redis.call('SREM', ARGV[1] .. 'fileref:' .. found[2], id)
  end
end
return taken
