-- Creates batch ARGV[2] from input file KEYS[1] in one step.
if redis.call('EXISTS', KEYS[3]) == 1 then
  return 'EXISTS'
end
local file = redis.call('HMGET', KEYS[1], 'tenant', 'deleted', 'expires_at', 'purpose')
if file[1] ~= ARGV[1] or file[2] == '1' then
  return 'NO_FILE'
end
local expires = tonumber(file[3]) or 0
if expires > 0 and tonumber(redis.call('TIME')[1]) >= expires then
  return 'NO_FILE'
end
if file[4] ~= 'batch' then
  return 'NOT_BATCH'
end
-- Hold the input, queue and list the batch, and write the job KEYS[3] last.
redis.call('SADD', KEYS[2], ARGV[2])
redis.call('ZADD', KEYS[4], ARGV[3], ARGV[2])
redis.call('ZADD', KEYS[5], 0, ARGV[4])
-- KEYS[6] lists the batches that never ran by the end of their window ARGV[5], for the expiry scan.
if tonumber(ARGV[5]) > 0 then
  redis.call('ZADD', KEYS[6], ARGV[5], ARGV[2])
end
redis.call('HSET', KEYS[3], unpack(ARGV, 6))
return 'OK'
