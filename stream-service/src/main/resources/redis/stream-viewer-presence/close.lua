redis.call('SET', KEYS[1], '1', 'PX', ARGV[1])
redis.call('UNLINK', KEYS[2])
return 1
