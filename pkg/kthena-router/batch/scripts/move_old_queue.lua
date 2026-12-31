-- Moves the 100 oldest batches that a build without checkpoints queued in KEYS[1] to the queue KEYS[2].
local old = redis.call('ZRANGE', KEYS[1], 0, 99, 'WITHSCORES')
for i = 1, #old, 2 do
  local id = old[i]
  -- The batch keeps its place in the queue.
  redis.call('ZADD', KEYS[2], old[i + 1], id)
  redis.call('ZREM', KEYS[1], id)
  -- Such a build kept no expiry index KEYS[3], so a batch that still waits enters it here.
  local job = redis.call('HMGET', ARGV[1] .. 'job:' .. id, 'status', 'expires_at')
  if job[1] == 'validating' and (tonumber(job[2]) or 0) > 0 then
    redis.call('ZADD', KEYS[3], job[2], id)
  end
end
return #old / 2
