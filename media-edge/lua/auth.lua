local cjson = require("cjson.safe")
local digest = require("resty.openssl.digest")
local pkey = require("resty.openssl.pkey")
local cors = require("cors")
local jwks = require("jwks")
local origin = require("origin")

cjson.decode_invalid_numbers(false)

-- 1. Always handle CORS (including OPTIONS preflight) before JWT auth
-- so browsers receive CORS headers even on 204/401/403 responses.
cors.handle()

local method = ngx.req.get_method()
if method ~= "GET" and method ~= "HEAD" then
    return ngx.exit(ngx.HTTP_NOT_ALLOWED)
end

local session_id = ngx.var[1]
if not session_id or session_id == "" then
    return ngx.exit(ngx.HTTP_NOT_FOUND)
end
local expected_path = "live/" .. session_id

local cdn_secret = os.getenv("MEDIA_EDGE_CDN_SECRET")
if not cdn_secret or cdn_secret == "" then
    ngx.log(ngx.ERR, "media-edge: MEDIA_EDGE_CDN_SECRET is not configured")
    return ngx.exit(ngx.HTTP_INTERNAL_SERVER_ERROR)
end

local expected_issuer = os.getenv("STREAM_MEDIA_ISSUER") or "reallive-stream"
local expected_audience = os.getenv("STREAM_MEDIA_AUDIENCE") or "reallive-media"

local auth_header = ngx.var.http_authorization
if not auth_header then
    return ngx.exit(ngx.HTTP_UNAUTHORIZED)
end

-- RFC 6750 single-space Bearer token extraction.
local token = auth_header:match("^Bearer ([A-Za-z0-9_%-]+%.[A-Za-z0-9_%-]+%.[A-Za-z0-9_%-]+)$")
if not token then
    return ngx.exit(ngx.HTTP_UNAUTHORIZED)
end

local TOKEN_CACHE = ngx.shared.token_cache
local TOKEN_CACHE_MAX_TTL_SEC = 10
local NBF_CLOCK_SKEW_SEC = 5

local function sha256_b64(input)
    local d, err = digest.new("sha256")
    if not d then
        return nil, err
    end
    local hash, final_err = d:final(input)
    if not hash then
        return nil, final_err
    end
    return ngx.encode_base64(hash), nil
end

local function b64url_decode(input)
    if type(input) ~= "string" or input == "" then
        return nil
    end
    local s = input:gsub("-", "+"):gsub("_", "/")
    local rem = #s % 4
    if rem == 2 then
        s = s .. "=="
    elseif rem == 3 then
        s = s .. "="
    elseif rem == 1 then
        return nil
    end
    return ngx.decode_base64(s)
end

local function audience_matches(aud, expected)
    if type(aud) == "string" then
        return aud == expected
    end
    if type(aud) == "table" then
        for _, entry in ipairs(aud) do
            if entry == expected then
                return true
            end
        end
    end
    return false
end

local function has_read_permission(permissions, target_path)
    if type(permissions) ~= "table" then
        return false
    end
    for _, perm in ipairs(permissions) do
        if type(perm) == "table"
            and perm.action == "read"
            and perm.path == target_path
        then
            return true
        end
    end
    return false
end

local function attach_origin_shield_headers()
    local ok, err = origin.prepare_peer()
    if not ok then
        ngx.log(ngx.ERR, "media-edge: unable to resolve origin peer: ", err)
        return ngx.exit(ngx.HTTP_BAD_GATEWAY)
    end
    ngx.req.clear_header("Cookie")
    ngx.req.set_header("Authorization", "Bearer " .. cdn_secret)
end

-- Fast path: positive verification cache (strictly bounded by exp and <= 10s).
local now = ngx.time()
local cache_key = sha256_b64(token .. "|" .. expected_path)
if cache_key then
    local cached = TOKEN_CACHE:get(cache_key)
    if type(cached) == "string" then
        local exp_str, cached_sub = cached:match("^([^|]+)|(.*)$")
        local cached_exp = exp_str and tonumber(exp_str) or nil
        if cached_exp and now < cached_exp then
            ngx.ctx.ccu_session_id = session_id
            ngx.ctx.ccu_viewer_sub = cached_sub
            attach_origin_shield_headers()
            return
        end
    end
end

local header_b64, payload_b64, sig_b64 = token:match("^([^%.]+)%.([^%.]+)%.([^%.]+)$")
if not header_b64 or not payload_b64 or not sig_b64 then
    return ngx.exit(ngx.HTTP_UNAUTHORIZED)
end

local header_raw = b64url_decode(header_b64)
local payload_raw = b64url_decode(payload_b64)
local sig_raw = b64url_decode(sig_b64)
if not header_raw or not payload_raw or not sig_raw then
    return ngx.exit(ngx.HTTP_UNAUTHORIZED)
end

local header = cjson.decode(header_raw)
local payload = cjson.decode(payload_raw)
if type(header) ~= "table" or type(payload) ~= "table" then
    return ngx.exit(ngx.HTTP_UNAUTHORIZED)
end

-- Strictly enforce RS256 (prevents alg=none and HMAC confusion attacks).
if header.alg ~= "RS256" or type(header.kid) ~= "string" or header.kid == "" then
    return ngx.exit(ngx.HTTP_UNAUTHORIZED)
end

-- Fail-closed validation of issuer, audience, expiration, and optional nbf.
if payload.iss ~= expected_issuer or not audience_matches(payload.aud, expected_audience) then
    return ngx.exit(ngx.HTTP_UNAUTHORIZED)
end

if type(payload.exp) ~= "number" or not (now < payload.exp) then
    return ngx.exit(ngx.HTTP_UNAUTHORIZED)
end

if payload.nbf ~= nil then
    if type(payload.nbf) ~= "number" or not ((now + NBF_CLOCK_SKEW_SEC) >= payload.nbf) then
        return ngx.exit(ngx.HTTP_UNAUTHORIZED)
    end
end

-- Cryptographically verify RS256 signature BEFORE trusting authorization claims.
local pem, jwks_err = jwks.get_pem(header.kid)
if not pem then
    if jwks_err == "jwks_unavailable" then
        return ngx.exit(ngx.HTTP_SERVICE_UNAVAILABLE)
    end
    return ngx.exit(ngx.HTTP_UNAUTHORIZED)
end

local pub_key, key_err = pkey.new(pem, { format = "PEM", type = "pu" })
if not pub_key then
    ngx.log(ngx.ERR, "media-edge: failed to construct RSA public key: ", key_err)
    return ngx.exit(ngx.HTTP_INTERNAL_SERVER_ERROR)
end

local signing_input = header_b64 .. "." .. payload_b64
local verified, verify_err = pub_key:verify(sig_raw, signing_input, "sha256", pkey.PADDINGS.RSA_PKCS1_PADDING)
if not verified then
    if verify_err then
        ngx.log(ngx.DEBUG, "media-edge: signature verification failed: ", verify_err)
    end
    return ngx.exit(ngx.HTTP_UNAUTHORIZED)
end

-- Signature is valid; now enforce least-privilege stream path permission.
if not has_read_permission(payload.mediamtx_permissions, expected_path) then
    return ngx.exit(ngx.HTTP_FORBIDDEN)
end

local subject = ""
if type(payload.sub) == "string" and not payload.sub:find("|", 1, true) then
    subject = payload.sub
end
ngx.ctx.ccu_session_id = session_id
ngx.ctx.ccu_viewer_sub = subject

if cache_key then
    local remaining = payload.exp - now
    if remaining >= 1 then
        TOKEN_CACHE:set(
            cache_key,
            tostring(payload.exp) .. "|" .. subject,
            math.min(TOKEN_CACHE_MAX_TTL_SEC, remaining)
        )
    end
end

attach_origin_shield_headers()
