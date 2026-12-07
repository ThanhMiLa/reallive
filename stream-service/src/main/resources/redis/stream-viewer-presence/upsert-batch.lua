if redis.call('EXISTS', KEYS[1]) == 1 then
    return 0
end
if #ARGV >= 4 then
    redis.call('ZADD', KEYS[2], 'GT', unpack(ARGV, 3))
end
redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', ARGV[1])
if redis.call('ZCARD', KEYS[2]) > 0 then
    redis.call('EXPIRE', KEYS[2], ARGV[2])
else
    redis.call('UNLINK', KEYS[2])
end
return 1
