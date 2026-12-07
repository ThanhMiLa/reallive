local M = {}

function M.resolve_from_hosts_file(hostname)
    local target = string.lower(hostname)
    local file = io.open("/etc/hosts", "r")
    if not file then
        return nil
    end
    local resolved = nil
    for line in file:lines() do
        local cleaned = line:gsub("#.*$", "")
        local ip, rest = cleaned:match("^%s*(%S+)%s+(.+)$")
        if ip and rest and not ip:find(":") then
            for alias in rest:gmatch("%S+") do
                if string.lower(alias) == target then
                    resolved = ip
                    break
                end
            end
        end
        if resolved then
            break
        end
    end
    file:close()
    return resolved
end

function M.rewrite_url_with_hosts_fallback(raw_url)
    local scheme, authority, path = raw_url:match("^(https?)://([^/]+)(.*)$")
    if not scheme or not authority then
        return raw_url, nil, nil
    end
    local host, port_part = authority:match("^([^:]+)(:%d+)$")
    if not host then
        host = authority
        port_part = ""
    end
    if host:match("^%d+%.%d+%.%d+%.%d+$") then
        return raw_url, nil, nil
    end
    local ip = M.resolve_from_hosts_file(host)
    if not ip then
        return raw_url, nil, nil
    end
    local host_header = host .. port_part
    local rewritten = scheme .. "://" .. ip .. port_part .. (path ~= "" and path or "/")
    local sni = (scheme == "https") and host or nil
    return rewritten, host_header, sni
end

return M
