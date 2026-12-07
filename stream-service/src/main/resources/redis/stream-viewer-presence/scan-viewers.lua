if redis.call('EXISTS', KEYS[1]) == 1 then
    return {'CLOSED'}
end
local cutoff = tonumber(ARGV[3])
local scan = redis.call('ZSCAN', KEYS[2], ARGV[1], 'COUNT', ARGV[2])
local result = {'ACTIVE', scan[1]}
local entries = scan[2]
for i = 1, #entries, 2 do
    local score = tonumber(entries[i + 1])
    if score and score > cutoff then
        result[#result + 1] = entries[i]
    end
end
return result
