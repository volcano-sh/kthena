-- Records counts ARGV[2..4] on job KEYS[1] for the run with fence ARGV[1].
if redis.call('HGET', KEYS[1], 'fence') ~= ARGV[1] then
  return 'NOT_OWNER'
end
local status = redis.call('HGET', KEYS[1], 'status')
if status ~= 'in_progress' and status ~= 'cancelling' then
  return 'STATUS_CHANGED'
end
local done = tonumber(ARGV[3]) + tonumber(ARGV[4])
local saved = redis.call('HMGET', KEYS[2], 'completed', 'failed')
local before = (tonumber(saved[1]) or 0) + (tonumber(saved[2]) or 0)
-- A batch with a new line done is not stuck, so its attempts start again.
if done > before then
  redis.call('HSET', KEYS[1], 'attempts', 0)
end
-- A checkpoint that got stuck in the network can arrive after a newer one, and then changes nothing.
if done >= before then
  -- Absolute values, so a retry changes nothing.
  redis.call('HSET', KEYS[1], 'total', ARGV[2], 'completed', ARGV[3], 'failed', ARGV[4])
  -- The checkpoint KEYS[2] also keeps the segments ARGV[5] and the done lines ARGV[6], in format ARGV[7].
  redis.call('HSET', KEYS[2], 'v', ARGV[7], 'total', ARGV[2], 'completed', ARGV[3], 'failed', ARGV[4], 'segments', ARGV[5], 'done', ARGV[6])
end
-- Answer CANCELLED or EXPIRED when the run must end the batch now.
if status == 'cancelling' then
  return 'CANCELLED'
end
local expires = tonumber(redis.call('HGET', KEYS[1], 'expires_at')) or 0
if expires > 0 and tonumber(redis.call('TIME')[1]) >= expires then
  return 'EXPIRED'
end
return 'OK'
