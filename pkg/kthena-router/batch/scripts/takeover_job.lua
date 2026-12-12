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
return taken
