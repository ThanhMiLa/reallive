local cjson = require("cjson.safe")
local http = require("resty.http")
local resty_lock = require("resty.lock")
local pkey = require("resty.openssl.pkey")

cjson.decode_invalid_numbers(false)

local M = {}

local JWKS_DICT = ngx.shared.jwks_cache
local FRESH_TTL_SEC = 300
local STALE_TTL_SEC = 900
local BACKGROUND_INTERVAL_SEC = 240
local FORCE_REFRESH_COOLDOWN_SEC = 15
local FAILURE_BACKOFF_SEC = 10
local HTTP_TIMEOUT_MS = 2000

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

local function rewrite_url_with_hosts_fallback(raw_url)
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
    local ip = resolve_from_hosts_file(host)
    if not ip then
        return raw_url, nil, nil
    end
    local host_header = host .. port_part
    local rewritten = scheme .. "://" .. ip .. port_part .. (path ~= "" and path or "/")
    local sni = (scheme == "https") and host or nil
    return rewritten, host_header, sni
end

local function read_key_map(dict_key)
    local encoded = JWKS_DICT:get(dict_key)
    if type(encoded) ~= "string" then
        return nil
    end
    local decoded = cjson.decode(encoded)
    if type(decoded) ~= "table" then
        return nil
    end
    return decoded
end

local function lookup_active_key(kid)
    local active = read_key_map("active_jwks")
    if not active then
        return nil, false
    end
    return active[kid], true
end

local function lookup_stale_key(kid)
    local stale = read_key_map("stale_jwks")
    if not stale then
        return nil
    end
    return stale[kid]
end

local function fetch_and_store_jwks()
    local jwks_url = os.getenv("STREAM_MEDIA_JWKS_URL")
    if not jwks_url or jwks_url == "" then
        ngx.log(ngx.ERR, "media-edge: STREAM_MEDIA_JWKS_URL is not configured")
        return false, "jwks_unconfigured"
    end

    local request_url, host_header, sni = rewrite_url_with_hosts_fallback(jwks_url)
    local client = http.new()
    client:set_timeout(HTTP_TIMEOUT_MS)

    local headers = {
        ["Accept"] = "application/json",
    }
    if host_header then
        headers["Host"] = host_header
    end

    local request_opts = {
        method = "GET",
        headers = headers,
        ssl_verify = true,
    }
    if sni then
        request_opts.ssl_server_name = sni
    end

    local res, err = client:request_uri(request_url, request_opts)
    if not res then
        ngx.log(ngx.WARN, "media-edge: JWKS fetch failed: ", err)
        return false, "jwks_fetch_failed"
    end
    if res.status ~= 200 then
        ngx.log(ngx.WARN, "media-edge: JWKS endpoint returned HTTP ", res.status)
        return false, "jwks_http_" .. tostring(res.status)
    end

    local payload, decode_err = cjson.decode(res.body)
    if not payload or type(payload.keys) ~= "table" then
        ngx.log(ngx.ERR, "media-edge: invalid JWKS payload: ", decode_err or "missing keys array")
        return false, "jwks_invalid_json"
    end

    local next_keys = {}
    local loaded = 0
    for _, jwk in ipairs(payload.keys) do
        if type(jwk) == "table"
            and jwk.kty == "RSA"
            and type(jwk.kid) == "string"
            and jwk.kid ~= ""
            and (jwk.use == nil or jwk.use == "sig")
            and (jwk.alg == nil or jwk.alg == "RS256")
        then
            local encoded_jwk = cjson.encode(jwk)
            local key_obj, key_err = pkey.new(encoded_jwk, { format = "JWK", type = "pu" })
            if key_obj then
                local pem, pem_err = key_obj:to_PEM("public")
                if pem then
                    next_keys[jwk.kid] = pem
                    loaded = loaded + 1
                else
                    ngx.log(ngx.WARN, "media-edge: failed to export PEM for kid=", jwk.kid, ": ", pem_err)
                end
            else
                ngx.log(ngx.WARN, "media-edge: failed to parse JWK kid=", jwk.kid, ": ", key_err)
            end
        end
    end

    if loaded == 0 then
        ngx.log(ngx.ERR, "media-edge: JWKS contained no usable RS256 signing keys")
        return false, "jwks_no_keys"
    end

    -- Atomically replace both active and stale key maps so revoked keys are immediately evicted.
    local serialized = cjson.encode(next_keys)
    JWKS_DICT:set("active_jwks", serialized, FRESH_TTL_SEC)
    JWKS_DICT:set("stale_jwks", serialized, STALE_TTL_SEC)
    JWKS_DICT:delete("__fetch_backoff")
    ngx.log(ngx.INFO, "media-edge: loaded ", loaded, " RSA public key(s) from JWKS")
    return true, nil
end

local function refresh_locked(requested_kid, is_background)
    local lock, lock_err = resty_lock:new("jwks_locks", { exptime = 10, timeout = 3 })
    if not lock then
        ngx.log(ngx.ERR, "media-edge: failed to create JWKS lock: ", lock_err)
        return false, "jwks_lock_error"
    end

    local elapsed, acquire_err = lock:lock("jwks_refresh")
    if not elapsed then
        ngx.log(ngx.WARN, "media-edge: failed to acquire JWKS lock: ", acquire_err)
        return false, "jwks_lock_timeout"
    end

    local ok, err = true, nil
    -- Double-check inside the lock to prevent sequential thundering herd fetches.
    if not is_background then
        local existing_pem, has_active = lookup_active_key(requested_kid)
        if existing_pem then
            ok, err = true, nil
        elseif has_active and JWKS_DICT:get("__force_cooldown") then
            ok, err = false, "unknown_kid_cooldown"
        elseif JWKS_DICT:get("__fetch_backoff") then
            ok, err = false, "jwks_backoff"
        else
            ok, err = fetch_and_store_jwks()
            if ok and has_active then
                JWKS_DICT:set("__force_cooldown", true, FORCE_REFRESH_COOLDOWN_SEC)
            elseif not ok then
                JWKS_DICT:set("__fetch_backoff", true, FAILURE_BACKOFF_SEC)
            end
        end
    else
        ok, err = fetch_and_store_jwks()
        if not ok then
            JWKS_DICT:set("__fetch_backoff", true, FAILURE_BACKOFF_SEC)
        end
    end

    local unlocked, unlock_err = lock:unlock()
    if not unlocked then
        ngx.log(ngx.WARN, "media-edge: failed to unlock JWKS lock: ", unlock_err)
    end
    return ok, err
end

function M.get_pem(kid)
    if type(kid) ~= "string" or kid == "" then
        return nil, "missing_kid"
    end

    local fresh, has_active = lookup_active_key(kid)
    if fresh then
        return fresh, nil
    end

    if has_active and JWKS_DICT:get("__force_cooldown") then
        return nil, "unknown_kid"
    end

    if not has_active and JWKS_DICT:get("__fetch_backoff") then
        local stale = lookup_stale_key(kid)
        if stale then
            return stale, nil
        end
        return nil, "jwks_unavailable"
    end

    local ok, err = refresh_locked(kid, false)
    local refreshed = lookup_active_key(kid)
    if refreshed then
        return refreshed, nil
    end

    if not ok then
        if err == "unknown_kid_cooldown" then
            return nil, "unknown_kid"
        end
        local stale = lookup_stale_key(kid)
        if stale then
            return stale, nil
        end
        return nil, "jwks_unavailable"
    end

    return nil, "unknown_kid"
end

function M.start_background_refresh()
    if ngx.worker.id() ~= 0 then
        return
    end

    local function background_job(premature)
        if premature then
            return
        end
        refresh_locked(nil, true)
    end

    local ok1, err1 = ngx.timer.at(0, background_job)
    if not ok1 then
        ngx.log(ngx.ERR, "media-edge: failed to schedule startup JWKS fetch: ", err1)
    end

    local ok2, err2 = ngx.timer.every(BACKGROUND_INTERVAL_SEC, background_job)
    if not ok2 then
        ngx.log(ngx.ERR, "media-edge: failed to schedule periodic JWKS fetch: ", err2)
    end
end

return M
