local cjson = require("cjson.safe")
local hosts = require("hosts")
local http = require("resty.http")

cjson.encode_empty_table_as_object(false)

local M = {}

local CCU_BUFFER = ngx.shared.ccu_buffer
local ENTRY_TTL_SEC = 60
local DEFAULT_FLUSH_INTERVAL_SEC = 5
local MIN_FLUSH_INTERVAL_SEC = 1
local MAX_FLUSH_INTERVAL_SEC = 60
local HTTP_TIMEOUT_MS = 2000
local KEEPALIVE_TIMEOUT_MS = 30000
local KEEPALIVE_POOL_SIZE = 4
local MAX_DRAIN_KEYS = 20000
local MAX_SESSIONS_PER_REQUEST = 100
local MAX_VIEWERS_PER_SESSION = 2000
local MAX_TOTAL_VIEWERS_PER_REQUEST = 2000
local WARN_THROTTLE_SEC = 30

local UUID_PATTERN = "^"
    .. "[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]%-"
    .. "[0-9a-f][0-9a-f][0-9a-f][0-9a-f]%-"
    .. "[0-9a-f][0-9a-f][0-9a-f][0-9a-f]%-"
    .. "[0-9a-f][0-9a-f][0-9a-f][0-9a-f]%-"
    .. "[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]$"

local function trim(value)
    if type(value) ~= "string" then
        return ""
    end
    return value:match("^%s*(.-)%s*$")
end

local function parse_enabled()
    return string.lower(trim(os.getenv("STREAM_CCU_ENABLED"))) == "true"
end

local function parse_flush_interval()
    local raw = trim(os.getenv("MEDIA_EDGE_CCU_FLUSH_INTERVAL_SEC"))
    local parsed = tonumber(raw)
    if not parsed or parsed ~= parsed then
        return DEFAULT_FLUSH_INTERVAL_SEC
    end
    if parsed < MIN_FLUSH_INTERVAL_SEC then
        return MIN_FLUSH_INTERVAL_SEC
    end
    if parsed > MAX_FLUSH_INTERVAL_SEC then
        return MAX_FLUSH_INTERVAL_SEC
    end
    return parsed
end

local function parse_heartbeat_url()
    local raw = trim(os.getenv("STREAM_VIEWER_HEARTBEAT_URL"))
    if raw == "" then
        return nil
    end
    if raw:find("[?#%s@]") then
        return nil
    end
    local scheme, authority = raw:match("^(https?)://([^/]+)")
    if not scheme or not authority then
        return nil
    end
    return raw
end

local ENABLED = parse_enabled()
local FLUSH_INTERVAL_SEC = parse_flush_interval()
local HEARTBEAT_URL = parse_heartbeat_url()

local flushing = false
local last_buffer_warn_at = 0

local function is_valid_uuid(value)
    return type(value) == "string" and #value == 36 and value:match(UUID_PATTERN) ~= nil
end

function M.record_segment()
    if not ENABLED or not CCU_BUFFER then
        return
    end

    if ngx.req.get_method() ~= "GET" then
        return
    end

    local status = ngx.status
    if status ~= 200 and status ~= 206 then
        return
    end

    local uri = ngx.var.uri
    if type(uri) ~= "string" or uri:match("_init%.mp4$") then
        return
    end

    local session_id = ngx.ctx.ccu_session_id
    local viewer_sub = ngx.ctx.ccu_viewer_sub
    if not is_valid_uuid(session_id) or not is_valid_uuid(viewer_sub) then
        return
    end

    local now_ms = math.floor(ngx.now() * 1000)
    local ok, err, forcible = CCU_BUFFER:set(session_id .. ":" .. viewer_sub, now_ms, ENTRY_TTL_SEC)
    if not ok or forcible then
        local now_sec = ngx.now()
        if (now_sec - last_buffer_warn_at) >= WARN_THROTTLE_SEC then
            last_buffer_warn_at = now_sec
            if not ok then
                ngx.log(ngx.WARN, "media-edge: ccu buffer write failed: ", err)
            else
                ngx.log(ngx.WARN, "media-edge: ccu buffer LRU-evicted older entries under pressure")
            end
        end
    end
end

local function send_batch(sessions_chunk, viewer_count)
    if #sessions_chunk == 0 then
        return
    end

    local payload = {
        sentAtMs = math.floor(ngx.now() * 1000),
        sessions = sessions_chunk,
    }
    local body, encode_err = cjson.encode(payload)
    if not body then
        ngx.log(ngx.WARN, "media-edge: failed to encode ccu heartbeat payload: ", encode_err)
        return
    end

    local request_url, host_header, sni = hosts.rewrite_url_with_hosts_fallback(HEARTBEAT_URL)
    local client = http.new()
    client:set_timeout(HTTP_TIMEOUT_MS)

    local headers = {
        ["Content-Type"] = "application/json",
        ["Accept"] = "application/json",
    }
    if host_header then
        headers["Host"] = host_header
    end

    local request_opts = {
        method = "POST",
        body = body,
        headers = headers,
        ssl_verify = true,
        keepalive_timeout = KEEPALIVE_TIMEOUT_MS,
        keepalive_pool = KEEPALIVE_POOL_SIZE,
    }
    if sni then
        request_opts.ssl_server_name = sni
    end

    local res, req_err = client:request_uri(request_url, request_opts)
    if not res then
        ngx.log(
            ngx.WARN,
            "media-edge: ccu heartbeat flush failed (sessions=",
            #sessions_chunk,
            ", viewers=",
            viewer_count,
            "): ",
            req_err
        )
        return
    end

    if res.status < 200 or res.status >= 300 then
        ngx.log(
            ngx.WARN,
            "media-edge: ccu heartbeat endpoint returned HTTP ",
            res.status,
            " (sessions=",
            #sessions_chunk,
            ", viewers=",
            viewer_count,
            ")"
        )
    end
end

local function flush_drained_sessions(by_session)
    local chunk_sessions = {}
    local chunk_viewers = 0

    for session_id, viewers in pairs(by_session) do
        local idx = 1
        local total = #viewers
        while idx <= total do
            local remaining_capacity = MAX_TOTAL_VIEWERS_PER_REQUEST - chunk_viewers
            if #chunk_sessions >= MAX_SESSIONS_PER_REQUEST or remaining_capacity <= 0 then
                send_batch(chunk_sessions, chunk_viewers)
                chunk_sessions = {}
                chunk_viewers = 0
                remaining_capacity = MAX_TOTAL_VIEWERS_PER_REQUEST
            end

            local slice_limit = math.min(MAX_VIEWERS_PER_SESSION, remaining_capacity)
            local end_idx = math.min(total, idx + slice_limit - 1)
            local slice = {}
            for i = idx, end_idx do
                slice[#slice + 1] = viewers[i]
            end
            chunk_sessions[#chunk_sessions + 1] = {
                sessionId = session_id,
                viewers = slice,
            }
            chunk_viewers = chunk_viewers + #slice
            idx = end_idx + 1
        end
    end

    if #chunk_sessions > 0 then
        send_batch(chunk_sessions, chunk_viewers)
    end
end

local function drain_and_flush()
    if not CCU_BUFFER then
        return
    end

    local keys = CCU_BUFFER:get_keys(MAX_DRAIN_KEYS)
    if not keys or #keys == 0 then
        return
    end

    if #keys >= MAX_DRAIN_KEYS then
        ngx.log(ngx.WARN, "media-edge: ccu buffer drain hit key cap (", MAX_DRAIN_KEYS, "); remaining entries will flush next tick")
    end

    local by_session = {}
    local has_entries = false

    for i = 1, #keys do
        local key = keys[i]
        local seen_ms = CCU_BUFFER:get(key)
        CCU_BUFFER:delete(key)
        if type(seen_ms) == "number" and seen_ms > 0 then
            local session_id, user_id = key:match("^([^:]+):([^:]+)$")
            if session_id and user_id then
                local list = by_session[session_id]
                if not list then
                    list = {}
                    by_session[session_id] = list
                end
                list[#list + 1] = {
                    userId = user_id,
                    seenAtMs = math.floor(seen_ms),
                }
                has_entries = true
            end
        end
    end

    if has_entries then
        flush_drained_sessions(by_session)
    end
end

function M.start_background_flush()
    if not ENABLED then
        return
    end

    if ngx.worker.id() ~= 0 then
        return
    end

    if not HEARTBEAT_URL then
        ngx.log(ngx.ERR, "media-edge: STREAM_CCU_ENABLED=true but STREAM_VIEWER_HEARTBEAT_URL is missing or invalid; CCU flush disabled")
        return
    end

    local function background_job(premature)
        if premature or flushing then
            return
        end
        flushing = true
        local ok, err = pcall(drain_and_flush)
        flushing = false
        if not ok then
            ngx.log(ngx.WARN, "media-edge: ccu background flush error: ", err)
        end
    end

    local ok, err = ngx.timer.every(FLUSH_INTERVAL_SEC, background_job)
    if not ok then
        ngx.log(ngx.ERR, "media-edge: failed to schedule periodic CCU flush: ", err)
    end
end

return M
