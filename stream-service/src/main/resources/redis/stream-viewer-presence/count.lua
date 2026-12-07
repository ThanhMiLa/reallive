if redis.call('EXISTS', KEYS[1]) == 1 then
    return 0
end
return redis.call('ZCOUNT', KEYS[2], '(' .. ARGV[1], '+inf')
