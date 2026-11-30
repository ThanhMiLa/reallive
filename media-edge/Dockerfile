FROM openresty/openresty:1.27.1.2-alpine-fat

RUN apk add --no-cache ca-certificates && \
    /usr/local/openresty/luajit/bin/luarocks install lua-resty-openssl 1.10.0-1 && \
    /usr/local/openresty/luajit/bin/luarocks install lua-resty-http 0.18.0-0

RUN mkdir -p /etc/openresty/lua /var/cache/openresty/hls && \
    chown -R nobody:nobody /var/cache/openresty/hls

COPY nginx.conf /usr/local/openresty/nginx/conf/nginx.conf
COPY lua/ /etc/openresty/lua/

RUN /usr/local/openresty/bin/openresty -t

EXPOSE 8888

CMD ["/usr/local/openresty/bin/openresty", "-g", "daemon off;"]
