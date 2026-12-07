local M = {}

local allowed_origins = nil

local function load_allowed_origins()
    if allowed_origins ~= nil then
        return allowed_origins
    end
    allowed_origins = {}
    local raw = os.getenv("MEDIA_EDGE_ALLOWED_ORIGINS") or ""
    for item in string.gmatch(raw, "[^,]+") do
        local trimmed = item:match("^%s*(.-)%s*$")
        if trimmed ~= "" then
            allowed_origins[trimmed] = true
        end
    end
    return allowed_origins
end

function M.handle()
    local origins = load_allowed_origins()
    local origin = ngx.var.http_origin
    local is_allowed = origin ~= nil and origins[origin] == true

    ngx.header["Vary"] = "Origin"
    if is_allowed then
        ngx.header["Access-Control-Allow-Origin"] = origin
        ngx.header["Access-Control-Allow-Methods"] = "GET, HEAD, OPTIONS"
        ngx.header["Access-Control-Allow-Headers"] = "Authorization, Range"
        ngx.header["Access-Control-Expose-Headers"] = "X-Cache-Status, Content-Length, Content-Range"
        ngx.header["Access-Control-Max-Age"] = "600"
    end

    if ngx.req.get_method() == "OPTIONS" then
        if is_allowed then
            return ngx.exit(ngx.HTTP_NO_CONTENT)
        end
        return ngx.exit(ngx.HTTP_FORBIDDEN)
    end
end

return M
