-- Moves job KEYS[1] from ARGV[2] to ARGV[3] for the run with fence ARGV[1].
if redis.call('HGET', KEYS[1], 'fence') ~= ARGV[1] then
  return 'NOT_OWNER'
end
local status = redis.call('HGET', KEYS[1], 'status')
if status == ARGV[3] then
  return 'OK'
end
if status ~= ARGV[2] then
  return 'STATUS_CHANGED'
end
local now = redis.call('TIME')[1]
-- Every line of a batch must be done inside its window.
if ARGV[3] == 'finalizing' then
  local expires = tonumber(redis.call('HGET', KEYS[1], 'expires_at')) or 0
  if expires > 0 and tonumber(now) >= expires then
    return 'EXPIRED'
  end
end
-- Each result file KEYS[5..] is recorded in the index KEYS[3] before the move.
local at = 7
for k = 5, #KEYS do
  -- ARGV[at] counts the index member and the record fields that follow it.
  local size = tonumber(ARGV[at])
  redis.call('ZADD', KEYS[3], 0, ARGV[at + 1])
  redis.call('HSET', KEYS[k], unpack(ARGV, at + 2, at + size))
  at = at + size + 1
end
-- ARGV[4] lists the fields that get the time of the move.
local fields = {'status', ARGV[3]}
for stamp in string.gmatch(ARGV[4], '[^,]+') do
  fields[#fields + 1] = stamp
  fields[#fields + 1] = now
end
for i = at, #ARGV do
  fields[#fields + 1] = ARGV[i]
end
redis.call('HSET', KEYS[1], unpack(fields))
-- A final move lets go of the input in KEYS[2] and ends the lease in KEYS[4].
if ARGV[5] == '1' then
  redis.call('SREM', KEYS[2], ARGV[6])
  redis.call('ZREM', KEYS[4], ARGV[6])
end
return 'OK'
