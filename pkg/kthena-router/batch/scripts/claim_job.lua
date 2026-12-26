-- Claims the oldest runnable batch in KEYS[1] for holder ARGV[2] with fence ARGV[3].
local claimed = redis.call('GET', KEYS[2])
if claimed then
  return claimed
end
-- What a build without checkpoints queued in KEYS[5] moves over first, to the same place.
if redis.call('EXISTS', KEYS[5]) == 1 then
  redis.call('ZUNIONSTORE', KEYS[1], 2, KEYS[1], KEYS[5], 'AGGREGATE', 'MIN')
  redis.call('DEL', KEYS[5])
end
local time = redis.call('TIME')
local now = time[1]
for _ = 1, tonumber(ARGV[4]) do
  local item = redis.call('ZPOPMIN', KEYS[1])
  if #item == 0 then
    return false
  end
  -- A batch a runner reaches starts or ends now, so it leaves the expiry index KEYS[4].
  redis.call('ZREM', KEYS[4], item[1])
  local job = ARGV[1] .. 'job:' .. item[1]
  local found = redis.call('HMGET', job, 'status', 'expires_at', 'input_file_id')
  local status = found[1]
  local expires = tonumber(found[2]) or 0
  -- A batch that never ran and is past its window expires instead.
  if status == 'validating' and expires > 0 and tonumber(now) >= expires then
    redis.call('HSET', job, 'status', 'expired', 'expired_at', now)
    redis.call('SREM', ARGV[1] .. 'fileref:' .. found[3], item[1])
  elseif status == 'validating' or status == 'in_progress' or status == 'cancelling' or status == 'finalizing' then
    redis.call('HSET', job, 'holder', ARGV[2], 'fence', ARGV[3])
    -- Every claim counts as an attempt until a checkpoint shows progress.
    redis.call('HINCRBY', job, 'attempts', 1)
    if status == 'validating' then
      redis.call('HSET', job, 'status', 'in_progress', 'in_progress_at', now)
    end
    -- The lease in KEYS[3] ends ARGV[5] milliseconds from now.
    redis.call('ZADD', KEYS[3], now * 1000 + math.floor(time[2] / 1000) + ARGV[5], item[1])
    -- KEYS[2] notes the claim, so a retry with this fence returns the same batch.
    redis.call('SET', KEYS[2], item[1], 'EX', 600)
    return item[1]
  end
end
return false
