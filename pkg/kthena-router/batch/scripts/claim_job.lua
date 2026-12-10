-- Takes the oldest runnable batch in KEYS[1] for holder ARGV[2] with fence ARGV[3], noted in KEYS[2] so a retry returns the same one; a batch that never ran and is past its window expires instead.
local claimed = redis.call('GET', KEYS[2])
if claimed then
  return claimed
end
local now = redis.call('TIME')[1]
for _ = 1, tonumber(ARGV[4]) do
  local item = redis.call('ZPOPMIN', KEYS[1])
  if #item == 0 then
    return false
  end
  local job = ARGV[1] .. 'job:' .. item[1]
  local found = redis.call('HMGET', job, 'status', 'expires_at', 'input_file_id')
  local status = found[1]
  local expires = tonumber(found[2]) or 0
  if status == 'validating' and expires > 0 and tonumber(now) >= expires then
    redis.call('HSET', job, 'status', 'expired', 'expired_at', now)
    redis.call('SREM', ARGV[1] .. 'fileref:' .. found[3], item[1])
  elseif status == 'validating' or status == 'in_progress' or status == 'cancelling' then
    redis.call('HSET', job, 'holder', ARGV[2], 'fence', ARGV[3])
    if status == 'validating' then
      redis.call('HSET', job, 'status', 'in_progress', 'in_progress_at', now)
    end
    redis.call('SET', KEYS[2], item[1], 'EX', 600)
    return item[1]
  end
end
return false
