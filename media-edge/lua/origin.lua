local resolver = require("resty.dns.resolver")

local M = {}

local DNS_CACHE = ngx.shared.origin_dns_cache
local FRESH_TTL_SEC = 15
local STALE_TTL_SEC = 300
local DOCKER_DNS = { "127.0.0.11", 53 }

local parsed_origin = nil

local function parse_origin_config()
    if parsed_origin ~= nil then
        return parsed_origin
    end
    local raw = os.getenv("MEDIA_ORIGIN_BASE_URL")
    if not raw or raw == "" then
        raw = "http://media-server:8888"
    end
    raw = raw:gsub("/+$", "")
    local scheme, authority = raw:match("^(https?)://([^/]+)$")
    if not scheme or not authority then
        ngx.log(ngx.ERR, "media-edge: invalid MEDIA_ORIGIN_BASE_URL")
        return nil
    end
    local host, port_str = authority:match("^([^:]+):(%d+)$")
    local port = nil
    if host and port_str then
        port = tonumber(port_str)
    else
        host = authority
        port = (scheme == "https") and 443 or 80
    end
    if not host or host == "" or not port or port < 1 or port > 65535 then
        ngx.log(ngx.ERR, "media-edge: invalid host/port in MEDIA_ORIGIN_BASE_URL")
        return nil
    end
    parsed_origin = {
        host = host,
        port = port,
        host_header = host .. ":" .. tostring(port),
    }
    return parsed_origin
end

local function resolve_from_hosts_file(hostname)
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

local function resolve_ipv4(host)
    if host:match("^%d+%.%d+%.%d+%.%d+$") then
        return host, nil
    end

    local cached = DNS_CACHE:get("ip:" .. host)
    if cached then
        return cached, nil
    end

    local from_hosts = resolve_from_hosts_file(host)
    if from_hosts then
        DNS_CACHE:set("ip:" .. host, from_hosts, FRESH_TTL_SEC)
        DNS_CACHE:set("stale:" .. host, from_hosts, STALE_TTL_SEC)
        return from_hosts, nil
    end

    local r, r_err = resolver:new({
        nameservers = { DOCKER_DNS },
        retrans = 2,
        timeout = 1000,
    })
    if not r then
        ngx.log(ngx.WARN, "media-edge: failed to initialize DNS resolver: ", r_err)
    else
        local answers, q_err = r:query(host, { qtype = r.TYPE_A })
        if answers and not answers.errcode then
            for _, ans in ipairs(answers) do
                if ans.type == r.TYPE_A and ans.address then
                    local ttl = FRESH_TTL_SEC
                    if type(ans.ttl) == "number" and ans.ttl >= 1 and ans.ttl < ttl then
                        ttl = ans.ttl
                    end
                    DNS_CACHE:set("ip:" .. host, ans.address, ttl)
                    DNS_CACHE:set("stale:" .. host, ans.address, STALE_TTL_SEC)
                    return ans.address, nil
                end
            end
        else
            ngx.log(ngx.WARN, "media-edge: DNS query failed for ", host, ": ", q_err or (answers and answers.errstr) or "unknown")
        end
    end

    local stale = DNS_CACHE:get("stale:" .. host)
    if stale then
        return stale, nil
    end

    return nil, "origin_dns_failed"
end

function M.prepare_peer()
    local cfg = parse_origin_config()
    if not cfg then
        return false, "origin_config_invalid"
    end
    local ip, err = resolve_ipv4(cfg.host)
    if not ip then
        return false, err
    end
    ngx.ctx.origin_ip = ip
    ngx.ctx.origin_port = cfg.port
    ngx.var.origin_host = cfg.host_header
    return true, nil
end

return M
