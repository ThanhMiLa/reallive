local balancer = require("ngx.balancer")

local ip = ngx.ctx.origin_ip
local port = ngx.ctx.origin_port
if not ip or not port then
    ngx.log(ngx.ERR, "media-edge: missing resolved origin peer in ngx.ctx")
    return ngx.exit(ngx.HTTP_BAD_GATEWAY)
end

local ok, err = balancer.set_current_peer(ip, port)
if not ok then
    ngx.log(ngx.ERR, "media-edge: failed to set upstream peer ", ip, ":", port, ": ", err)
    return ngx.exit(ngx.HTTP_BAD_GATEWAY)
end
