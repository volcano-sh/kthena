-- Extends the lease of job KEYS[1] in KEYS[2] by ARGV[3] milliseconds for the run with fence ARGV[1].
if redis.call('HGET', KEYS[1], 'fence') ~= ARGV[1] then
  return 'NOT_OWNER'
end
local status = redis.call('HGET', KEYS[1], 'status')
-- A batch that ended gets no lease back.
if status ~= 'in_progress' and status ~= 'cancelling' and status ~= 'finalizing' then
  return 'STATUS_CHANGED'
end
local time = redis.call('TIME')
redis.call('ZADD', KEYS[2], time[1] * 1000 + math.floor(time[2] / 1000) + ARGV[3], ARGV[2])
return 'OK'
