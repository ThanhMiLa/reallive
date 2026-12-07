#!/usr/bin/env python3
"""End-to-end verification suite for media-edge (OpenResty) + MediaMTX Origin Shield."""

import base64
import http.client
import http.server
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import time
from urllib.error import HTTPError, URLError
from urllib.parse import quote, urljoin
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener
from uuid import uuid4

SCRIPT_DIR = Path(__file__).resolve().parent
REPO_ROOT = SCRIPT_DIR.parents[2]
sys.path.insert(0, str(SCRIPT_DIR))
import fixture  # noqa: E402


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


OPENER = build_opener(ProxyHandler({}), NoRedirect())


def require(condition, message):
    if not condition:
        raise AssertionError(message)


def request_http(url, method="GET", token=None, headers=None, timeout=8):
    req_headers = dict(headers or {})
    if token is not None:
        req_headers["Authorization"] = "Bearer " + token
    req = Request(url, headers=req_headers, method=method)
    try:
        with OPENER.open(req, timeout=timeout) as resp:
            return resp.status, {k.lower(): v for k, v in resp.headers.items()}, resp.read()
    except HTTPError as err:
        body = err.read()
        hdrs = {k.lower(): v for k, v in err.headers.items()}
        err.close()
        return err.code, hdrs, body


def b64url_json(obj):
    raw = json.dumps(obj, separators=(",", ":")).encode()
    return base64.urlsafe_b64encode(raw).rstrip(b"=").decode("ascii")


def make_alg_none_token(path):
    now = int(time.time())
    header = b64url_json({"alg": "none", "typ": "JWT", "kid": fixture.KEY_ID})
    payload = b64url_json({
        "iss": fixture.ISSUER,
        "aud": fixture.AUDIENCE,
        "sub": str(uuid4()),
        "iat": now,
        "exp": now + 300,
        "mediamtx_permissions": [{"action": "read", "path": path}],
    })
    return f"{header}.{payload}.ZmFrZQ"


def make_custom_token(state, claims_override, header_override=None, key_file="private.pem", remove_claims=()):
    now = int(time.time())
    header = {"alg": "RS256", "typ": "JWT", "kid": fixture.KEY_ID}
    if header_override:
        header.update(header_override)
    payload = {
        "iss": fixture.ISSUER,
        "aud": fixture.AUDIENCE,
        "sub": str(uuid4()),
        "iat": now,
        "exp": now + 300,
        "jti": str(uuid4()),
    }
    payload.update(claims_override)
    for k in remove_claims:
        payload.pop(k, None)
    signing_input = f"{b64url_json(header)}.{b64url_json(payload)}".encode("ascii")
    sig = fixture.openssl("dgst", "-sha256", "-sign", state / key_file, data=signing_input)
    return f"{signing_input.decode('ascii')}.{fixture.b64url(sig)}"


def wait_for(predicate, timeout=15, message="Timed out waiting for condition"):
    deadline = time.monotonic() + timeout
    last_error = None
    while time.monotonic() < deadline:
        try:
            value = predicate()
            if value:
                return value
            last_error = None
        except (URLError, http.client.HTTPException, TimeoutError, OSError) as err:
            last_error = err
        time.sleep(0.2)
    if last_error is not None:
        raise AssertionError(f"{message} (last error: {type(last_error).__name__}: {last_error})") from last_error
    raise AssertionError(message)


def verify_wait_for_retries_transient_errors():
    attempts = {"count": 0}

    def flaky_probe():
        attempts["count"] += 1
        if attempts["count"] == 1:
            raise http.client.RemoteDisconnected("simulated early socket close")
        if attempts["count"] == 2:
            raise URLError("simulated connection refused during startup")
        return "ready"

    result = wait_for(flaky_probe, timeout=5, message="wait_for did not retry transient connection errors")
    require(result == "ready" and attempts["count"] == 3, f"Unexpected wait_for retry behavior: {result} {attempts}")
    print("PASS: wait-for-retries-transient-startup-errors", flush=True)


def verify_origin_keepalive_pool(state, net_name, jwks_url, cdn_secret, pid):
    """Verify 10 distinct cache-MISS requests on one client connection reuse 1 Edge->Origin TCP socket."""
    tcp_accepts = {"count": 0}
    origin_requests = {"count": 0}
    expected_auth = f"Bearer {cdn_secret}"

    class CountingOriginServer(http.server.ThreadingHTTPServer):
        def get_request(self):
            conn, addr = super().get_request()
            tcp_accepts["count"] += 1
            return conn, addr

    class OriginHandler(http.server.BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def do_GET(self):
            origin_requests["count"] += 1
            if self.headers.get("Authorization") != expected_auth:
                body = b"unauthorized"
                self.send_response(401)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
                return
            body = b"fake-fmp4-segment-payload"
            self.send_response(200)
            self.send_header("Content-Type", "video/mp4")
            self.send_header("Cache-Control", "public, max-age=3600")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, *args):
            pass

    origin_srv = CountingOriginServer(("0.0.0.0", 0), OriginHandler)
    origin_port = origin_srv.server_address[1]
    threading.Thread(target=origin_srv.serve_forever, daemon=True).start()

    pool_edge_name = f"edge-test-pool-{pid}"
    try:
        subprocess.run(
            [
                "docker", "run", "-d", "--rm",
                "--name", pool_edge_name,
                "--network", net_name,
                "--add-host=host.docker.internal:host-gateway",
                "-p", "127.0.0.1:18899:8888",
                "--tmpfs", "/var/cache/openresty/hls:size=32m,mode=0755,uid=65534,gid=65534",
                "-e", f"STREAM_MEDIA_JWKS_URL={jwks_url}",
                "-e", f"STREAM_MEDIA_ISSUER={fixture.ISSUER}",
                "-e", f"STREAM_MEDIA_AUDIENCE={fixture.AUDIENCE}",
                "-e", "MEDIA_EDGE_ALLOWED_ORIGINS=http://localhost:5173",
                "-e", f"MEDIA_EDGE_CDN_SECRET={cdn_secret}",
                "-e", f"MEDIA_ORIGIN_BASE_URL=http://host.docker.internal:{origin_port}",
                "reallive-media-edge:test",
            ],
            check=True,
            stdout=subprocess.DEVNULL,
        )
        wait_for(
            lambda: request_http("http://127.0.0.1:18899/healthz")[0] == 200,
            message="keepalive test media-edge did not become ready",
        )

        session_id = str(uuid4())
        live_path = f"live/{session_id}"
        viewer_jwt = fixture.issue(state, "read", live_path, 300, subject=str(uuid4()))

        # Send 10 distinct uncached segment requests over a single client keepalive connection
        # so all 10 requests are handled by the same OpenResty worker process.
        conn = http.client.HTTPConnection("127.0.0.1", 18899, timeout=8)
        try:
            for idx in range(10):
                conn.request(
                    "GET",
                    f"/{live_path}/keepalive_seg{idx}.mp4",
                    headers={"Authorization": f"Bearer {viewer_jwt}"},
                )
                resp = conn.getresponse()
                resp.read()
                cache_st = resp.getheader("X-Cache-Status")
                require(resp.status == 200 and cache_st == "MISS", f"Expected 200 MISS on seg{idx}, got {resp.status} {cache_st}")
        finally:
            conn.close()

        require(origin_requests["count"] == 10, f"Expected 10 origin requests, got {origin_requests['count']}")
        require(tcp_accepts["count"] == 1, f"Expected 1 pooled TCP connection to origin for 10 MISSes, got {tcp_accepts['count']}")
        print(f"PASS: origin-keepalive-pool-reused (10 MISSes -> {tcp_accepts['count']} TCP connection)", flush=True)
    finally:
        subprocess.run(["docker", "rm", "-f", pool_edge_name], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        origin_srv.shutdown()


def verify_ccu_segment_heartbeats(state, net_name, jwks_url, cdn_secret, pid):
    """Verify media-edge records only authenticated viewer segment fetches and flushes async batches."""
    expected_auth = f"Bearer {cdn_secret}"
    received_batches = []
    batch_lock = threading.Lock()
    collector_status = {"code": 200}

    class MockOriginHandler(http.server.BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def do_GET(self):
            if self.headers.get("Authorization") != expected_auth:
                body = b"unauthorized"
                self.send_response(401)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
                return
            if self.path.endswith("missing_seg99.mp4"):
                body = b"not found"
                self.send_response(404)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
                return
            body = b"#EXTM3U\n" if self.path.endswith(".m3u8") else b"fake-mp4-bytes"
            self.send_response(200)
            self.send_header("Content-Type", "application/vnd.apple.mpegurl" if self.path.endswith(".m3u8") else "video/mp4")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def do_HEAD(self):
            if self.headers.get("Authorization") != expected_auth:
                self.send_response(401)
                self.send_header("Content-Length", "0")
                self.end_headers()
                return
            self.send_response(200)
            self.send_header("Content-Type", "video/mp4")
            self.send_header("Content-Length", "14")
            self.end_headers()

        def log_message(self, *args):
            pass

    class HeartbeatCollectorHandler(http.server.BaseHTTPRequestHandler):
        def do_POST(self):
            length = int(self.headers.get("Content-Length", "0"))
            raw = self.rfile.read(length)
            if self.path == "/stream/internal/api/viewer-heartbeats":
                parsed = json.loads(raw.decode("utf-8"))
                with batch_lock:
                    received_batches.append({
                        "headers": {k.lower(): v for k, v in self.headers.items()},
                        "body": parsed,
                    })
                code = collector_status["code"]
                self.send_response(code)
                self.send_header("Content-Length", "0")
                self.end_headers()
                return
            self.send_response(404)
            self.send_header("Content-Length", "0")
            self.end_headers()

        def log_message(self, *args):
            pass

    origin_srv = http.server.ThreadingHTTPServer(("0.0.0.0", 0), MockOriginHandler)
    collector_srv = http.server.ThreadingHTTPServer(("0.0.0.0", 0), HeartbeatCollectorHandler)
    origin_port = origin_srv.server_address[1]
    collector_port = collector_srv.server_address[1]
    threading.Thread(target=origin_srv.serve_forever, daemon=True).start()
    threading.Thread(target=collector_srv.serve_forever, daemon=True).start()

    ccu_edge_name = f"edge-test-ccu-{pid}"
    try:
        subprocess.run(
            [
                "docker", "run", "-d", "--rm",
                "--name", ccu_edge_name,
                "--network", net_name,
                "--add-host=host.docker.internal:host-gateway",
                "-p", "127.0.0.1:18900:8888",
                "--tmpfs", "/var/cache/openresty/hls:size=32m,mode=0755,uid=65534,gid=65534",
                "-e", f"STREAM_MEDIA_JWKS_URL={jwks_url}",
                "-e", f"STREAM_MEDIA_ISSUER={fixture.ISSUER}",
                "-e", f"STREAM_MEDIA_AUDIENCE={fixture.AUDIENCE}",
                "-e", "MEDIA_EDGE_ALLOWED_ORIGINS=http://localhost:5173",
                "-e", f"MEDIA_EDGE_CDN_SECRET={cdn_secret}",
                "-e", f"MEDIA_ORIGIN_BASE_URL=http://host.docker.internal:{origin_port}",
                "-e", "STREAM_CCU_ENABLED=true",
                "-e", f"STREAM_VIEWER_HEARTBEAT_URL=http://host.docker.internal:{collector_port}/stream/internal/api/viewer-heartbeats",
                "-e", "MEDIA_EDGE_CCU_FLUSH_INTERVAL_SEC=1",
                "reallive-media-edge:test",
            ],
            check=True,
            stdout=subprocess.DEVNULL,
        )
        wait_for(
            lambda: request_http("http://127.0.0.1:18900/healthz")[0] == 200,
            message="CCU test media-edge did not become ready",
        )

        base = "http://127.0.0.1:18900"
        session_1 = str(uuid4())
        session_2 = str(uuid4())
        viewer_a = str(uuid4())
        viewer_b = str(uuid4())
        viewer_c = str(uuid4())

        jwt_a_s1 = fixture.issue(state, "read", f"live/{session_1}", 300, subject=viewer_a)
        jwt_b_s1 = fixture.issue(state, "read", f"live/{session_1}", 300, subject=viewer_b)
        jwt_c_s2 = fixture.issue(state, "read", f"live/{session_2}", 300, subject=viewer_c)
        jwt_worker_s1 = fixture.issue(state, "read", f"live/{session_1}", 300, subject="media-worker")

        # 1. Non-segment endpoints, worker, HEAD, OPTIONS, and 401/403/404 must NOT emit heartbeats.
        require(request_http(f"{base}/live/{session_1}/index.m3u8", token=jwt_a_s1)[0] == 200, "master failed")
        require(request_http(f"{base}/live/{session_1}/video_stream.m3u8", token=jwt_a_s1)[0] == 200, "media pl failed")
        require(request_http(f"{base}/live/{session_1}/video_init.mp4", token=jwt_a_s1)[0] == 200, "init failed")
        require(request_http(f"{base}/live/{session_1}/video_seg0.mp4", token=jwt_worker_s1)[0] == 200, "worker seg failed")
        require(request_http(f"{base}/live/{session_1}/video_seg0.mp4", method="HEAD", token=jwt_a_s1)[0] == 200, "HEAD failed")
        require(request_http(f"{base}/live/{session_1}/video_seg0.mp4", method="OPTIONS", headers={
            "Origin": "http://localhost:5173",
            "Access-Control-Request-Method": "GET",
            "Access-Control-Request-Headers": "authorization",
        })[0] == 204, "OPTIONS failed")
        require(request_http(f"{base}/live/{session_1}/video_seg0.mp4", token=None)[0] == 401, "401 expected")
        require(request_http(f"{base}/live/{session_1}/video_seg0.mp4", token=jwt_c_s2)[0] == 403, "403 expected")
        require(request_http(f"{base}/live/{session_1}/missing_seg99.mp4", token=jwt_a_s1)[0] == 404, "404 expected")

        time.sleep(1.6)
        with batch_lock:
            require(len(received_batches) == 0, f"Unexpected heartbeats for non-viewer/non-segment calls: {received_batches}")

        # 2. Viewer A hits MISS then token_cache HIT + seg2; Viewer B hits HIT; Viewer C watches session 2.
        st1, h1, _ = request_http(f"{base}/live/{session_1}/video_seg1.mp4", token=jwt_a_s1)
        st2, h2, _ = request_http(f"{base}/live/{session_1}/video_seg1.mp4", token=jwt_a_s1)
        st3, _, _ = request_http(f"{base}/live/{session_1}/video_seg2.mp4", token=jwt_a_s1)
        st4, h4, _ = request_http(f"{base}/live/{session_1}/video_seg1.mp4", token=jwt_b_s1)
        st5, _, _ = request_http(f"{base}/live/{session_2}/video_seg1.mp4", token=jwt_c_s2)
        require(st1 == 200 and h1.get("x-cache-status") == "MISS", f"Expected 200 MISS, got {st1} {h1}")
        require(st2 == 200 and h2.get("x-cache-status") == "HIT", f"Expected 200 HIT, got {st2} {h2}")
        require(st3 == 200 and st4 == 200 and h4.get("x-cache-status") == "HIT" and st5 == 200, "Segment fetches failed")

        def all_three_viewers_flushed():
            with batch_lock:
                seen = {}
                for batch in received_batches:
                    headers = batch["headers"]
                    require("authorization" not in headers, f"Heartbeat leaked Authorization header: {headers}")
                    require("cookie" not in headers, f"Heartbeat leaked Cookie header: {headers}")
                    body = batch["body"]
                    require(isinstance(body.get("sentAtMs"), int) and body["sentAtMs"] > 1_700_000_000_000, f"Bad sentAtMs: {body}")
                    for sess in body.get("sessions", []):
                        sid = sess["sessionId"]
                        for v in sess.get("viewers", []):
                            require(isinstance(v.get("seenAtMs"), int) and v["seenAtMs"] > 1_700_000_000_000, f"Bad seenAtMs: {v}")
                            seen.setdefault(sid, set()).add(v["userId"])
                return seen if (
                    seen.get(session_1) == {viewer_a, viewer_b}
                    and seen.get(session_2) == {viewer_c}
                ) else None

        wait_for(all_three_viewers_flushed, timeout=6, message="Did not receive expected CCU segment heartbeats")

        # 3. Verify token_cache fast-path HIT still reports viewer_a on a fresh flush window
        with batch_lock:
            received_batches.clear()
        st_fast, h_fast, _ = request_http(f"{base}/live/{session_1}/video_seg1.mp4", token=jwt_a_s1)
        require(st_fast == 200 and h_fast.get("x-cache-status") == "HIT", "Fast-path HIT failed")

        def viewer_a_only_flushed():
            with batch_lock:
                if not received_batches:
                    return None
                obs = [
                    (sess["sessionId"], v["userId"])
                    for b in received_batches
                    for sess in b["body"].get("sessions", [])
                    for v in sess.get("viewers", [])
                ]
                return obs if obs == [(session_1, viewer_a)] else None

        wait_for(viewer_a_only_flushed, timeout=6, message="token_cache fast-path HIT did not report viewer_a")

        # 4. Backend 503 on heartbeat collector must NOT disrupt HLS playback
        collector_status["code"] = 503
        st_resilient, _, _ = request_http(f"{base}/live/{session_1}/video_seg2.mp4", token=jwt_b_s1)
        require(st_resilient == 200, f"Playback failed when CCU collector returned 503: {st_resilient}")
        time.sleep(1.3)
        st_after_err, _, _ = request_http(f"{base}/live/{session_1}/video_seg2.mp4", token=jwt_b_s1)
        require(st_after_err == 200, f"Playback failed after failed CCU flush: {st_after_err}")

        print("PASS: ccu-segment-heartbeats-dedup-filtering-and-fault-isolation", flush=True)
    finally:
        subprocess.run(["docker", "rm", "-f", ccu_edge_name], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        origin_srv.shutdown()
        collector_srv.shutdown()


def run_suite():
    verify_wait_for_retries_transient_errors()
    require(shutil.which("docker"), "docker is required")
    require(shutil.which("ffmpeg") and shutil.which("ffprobe"), "ffmpeg and ffprobe are required")

    # Build media-edge image fresh from repo before testing
    print("Building reallive-media-edge:test ...", flush=True)
    subprocess.run(
        ["docker", "build", "-t", "reallive-media-edge:test", str(REPO_ROOT / "media-edge")],
        check=True,
    )

    # Ensure media-server image exists
    media_img_check = subprocess.run(
        ["docker", "image", "inspect", "reallive-media-server:1.21.2"],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    media_image = "reallive-media-server:1.21.2"
    if media_img_check.returncode != 0:
        media_image = "reallive-mediamtx:1.21.2"

    pid = os.getpid()
    net_name = f"reallive-edge-test-{pid}"
    origin_name = f"edge-test-origin-{pid}"
    edge_name = f"edge-test-node-{pid}"
    cdn_secret = f"test-cdn-secret-{uuid4().hex}"

    with tempfile.TemporaryDirectory() as tmp:
        state = Path(tmp) / "state"
        state.mkdir(mode=0o700)
        fixture.openssl("genpkey", "-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:2048", "-out", state / "private.pem")
        fixture.openssl("pkey", "-in", state / "private.pem", "-pubout", "-out", state / "public.pem")
        state_v2 = Path(tmp) / "state_v2"
        state_v2.mkdir(mode=0o700)
        fixture.openssl("genpkey", "-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:2048", "-out", state_v2 / "private.pem")
        fixture.openssl("pkey", "-in", state_v2 / "private.pem", "-pubout", "-out", state_v2 / "public.pem")
        jwks_v1 = fixture.jwks(state)
        jwks_v2 = fixture.jwks(state_v2)
        jwks_v2["keys"][0]["kid"] = "stream-rs256-v2"
        active_jwks = {"bytes": json.dumps(jwks_v1).encode()}

        jwks_hits = {"count": 0}

        class JwksHandler(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                if self.path == "/stream/internal/api/media/jwks":
                    jwks_hits["count"] += 1
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(active_jwks["bytes"])
                else:
                    self.send_response(404)
                    self.end_headers()

            def log_message(self, *args):
                pass

        jwks_server = http.server.ThreadingHTTPServer(("0.0.0.0", 0), JwksHandler)
        jwks_port = jwks_server.server_address[1]
        threading.Thread(target=jwks_server.serve_forever, daemon=True).start()

        ff = None
        try:
            subprocess.run(["docker", "network", "create", net_name], check=True, stdout=subprocess.DEVNULL)

            jwks_url = f"http://host.docker.internal:{jwks_port}/stream/internal/api/media/jwks"
            # Start private MediaMTX origin (NO host port 8888 exposed)
            subprocess.run(
                [
                    "docker", "run", "-d", "--rm",
                    "--name", origin_name,
                    "--network", net_name,
                    "--network-alias", "media-server",
                    "--add-host=host.docker.internal:host-gateway",
                    "-p", "127.0.0.1:18935:1935",
                    "-p", "127.0.0.1:18997:9997",
                    "-e", f"MTX_AUTHJWTJWKS={jwks_url}",
                    "-e", f"MTX_HLSCDNSECRET={cdn_secret}",
                    "-e", "STREAM_CCU_ENABLED=false",
                    "-v", f"{REPO_ROOT / 'media-server/config/mediamtx.yml'}:/mediamtx.yml:ro",
                    "--entrypoint", "/mediamtx",
                    media_image,
                    "/mediamtx.yml",
                ],
                check=True,
                stdout=subprocess.DEVNULL,
            )

            # Start media-edge container
            subprocess.run(
                [
                    "docker", "run", "-d", "--rm",
                    "--name", edge_name,
                    "--network", net_name,
                    "--add-host=host.docker.internal:host-gateway",
                    "-p", "127.0.0.1:18898:8888",
                    "--tmpfs", "/var/cache/openresty/hls:size=128m,mode=0755,uid=65534,gid=65534",
                    "-e", f"STREAM_MEDIA_JWKS_URL={jwks_url}",
                    "-e", f"STREAM_MEDIA_ISSUER={fixture.ISSUER}",
                    "-e", f"STREAM_MEDIA_AUDIENCE={fixture.AUDIENCE}",
                    "-e", "MEDIA_EDGE_ALLOWED_ORIGINS=http://localhost:5173,http://localhost:18082",
                    "-e", f"MEDIA_EDGE_CDN_SECRET={cdn_secret}",
                    "reallive-media-edge:test",
                ],
                check=True,
                stdout=subprocess.DEVNULL,
            )

            # 1. Healthchecks
            wait_for(
                lambda: request_http("http://127.0.0.1:18997/v3/info")[0] == 200,
                message="MediaMTX Control API did not become ready",
            )
            wait_for(
                lambda: request_http("http://127.0.0.1:18898/healthz")[0] == 200,
                message="media-edge /healthz did not become ready",
            )
            print("PASS: healthcheck-ready", flush=True)

            # Provision ingest + playback paths on Origin
            ingest_id = str(uuid4())
            session_id = str(uuid4())
            ingest_path = f"ingest/{ingest_id}"
            live_path = f"live/{session_id}"
            pub_jwt = fixture.issue(state, "publish", ingest_path, None)
            relay_jwt = fixture.issue(state, "read", ingest_path, None, subject="relay-internal")
            viewer_a_jwt = fixture.issue(state, "read", live_path, 300, subject=str(uuid4()))
            viewer_b_jwt = fixture.issue(state, "read", live_path, 300, subject=str(uuid4()))
            worker_jwt = fixture.issue(state, "read", live_path, 300, subject="media-worker")

            def control_post(path_suffix, payload):
                req = Request(
                    f"http://127.0.0.1:18997/v3/config/paths/add/{quote(path_suffix, safe='/')}",
                    data=json.dumps(payload).encode(),
                    headers={"Content-Type": "application/json"},
                    method="POST",
                )
                with OPENER.open(req, timeout=5) as resp:
                    require(resp.status == 200, f"Control API failed for {path_suffix}: {resp.status}")

            control_post(ingest_path, {"source": "publisher", "overridePublisher": False, "runOnRead": "", "runOnUnread": ""})
            control_post(
                live_path,
                {
                    "source": f"rtmp://127.0.0.1:1935/{ingest_path}?token={relay_jwt}",
                    "sourceOnDemand": False,
                    "runOnOnline": "",
                    "runOnOffline": "",
                },
            )

            # Start FFmpeg publisher
            ff = subprocess.Popen(
                [
                    "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-re",
                    "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=15",
                    "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100",
                    "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "15",
                    "-c:a", "aac", "-b:a", "64k",
                    "-f", "flv", f"rtmp://127.0.0.1:18935/{ingest_path}?token={pub_jwt}",
                ],
                stdin=subprocess.DEVNULL,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.PIPE,
            )

            edge_base = "http://127.0.0.1:18898"
            master_url = f"{edge_base}/{live_path}/index.m3u8"

            # 2. CORS preflight (no Authorization header)
            st, hdrs, _ = request_http(
                master_url,
                method="OPTIONS",
                headers={
                    "Origin": "http://localhost:5173",
                    "Access-Control-Request-Method": "GET",
                    "Access-Control-Request-Headers": "authorization",
                },
            )
            require(st == 204, f"Expected 204 for allowed CORS preflight, got {st}")
            require(hdrs.get("access-control-allow-origin") == "http://localhost:5173", "Missing ACAO on 204")
            require("authorization" in hdrs.get("access-control-allow-headers", "").lower(), "Missing Authorization in ACAH")
            require("x-cache-status" in hdrs.get("access-control-expose-headers", "").lower(), "Missing X-Cache-Status in ACEH")

            st_bad_cors, hdrs_bad_cors, _ = request_http(
                master_url,
                method="OPTIONS",
                headers={
                    "Origin": "http://untrusted.invalid",
                    "Access-Control-Request-Method": "GET",
                    "Access-Control-Request-Headers": "authorization",
                },
            )
            require(st_bad_cors == 403, f"Expected 403 for untrusted CORS preflight, got {st_bad_cors}")
            require("access-control-allow-origin" not in hdrs_bad_cors, "Untrusted origin must not receive ACAO")
            print("PASS: cors-preflight-and-allowlist", flush=True)

            # 3. Authenticated 4-stage HLS playback + clean playlists + decode + cache HIT across distinct viewers
            def master_ready():
                s, h, b = request_http(master_url, token=viewer_a_jwt, headers={"Origin": "http://localhost:5173"})
                return (s, h, b) if s == 200 and b.startswith(b"#EXTM3U") else None

            st, hdrs, master_body = wait_for(master_ready, timeout=15, message="Master playlist never became ready")
            master_text = master_body.decode()
            require("?session=" not in master_text, f"Master playlist leaked ?session=: {master_text}")
            require(hdrs.get("cache-control") == "no-store", f"Expected Cache-Control: no-store, got {hdrs.get('cache-control')}")
            require(hdrs.get("access-control-allow-origin") == "http://localhost:5173", "Missing ACAO on 200")
            require(hdrs.get("x-cache-status") in ("MISS", "HIT"), f"Unexpected X-Cache-Status: {hdrs.get('x-cache-status')}")

            # Second distinct viewer immediately hits RAM cache on master playlist (even with legacy ?cookieCheck=1)
            st_b, hdrs_b, _ = request_http(master_url + "?cookieCheck=1", token=viewer_b_jwt)
            require(st_b == 200 and hdrs_b.get("x-cache-status") == "HIT", f"Expected HIT for Viewer B master, got {st_b} {hdrs_b.get('x-cache-status')}")

            # Parse video & audio media playlists
            variants = [line.strip() for line in master_text.splitlines() if line.strip() and not line.startswith("#")]
            variants += re.findall(r'#EXT-X-MEDIA:[^\n]*URI="([^"]+)"', master_text)
            variants = list(dict.fromkeys(variants))
            require(len(variants) >= 2, f"Expected video and audio media playlists, got {variants}")

            media_urls = []
            init_url = None
            seg_url = None
            codecs = set()

            for variant in variants:
                pl_url = urljoin(master_url, variant)
                media_urls.append(pl_url)

                def pl_ready():
                    s, h, b = request_http(pl_url, token=viewer_a_jwt)
                    return (s, h, b) if s == 200 and b"#EXTINF:" in b else None

                _, pl_hdrs, pl_body = wait_for(pl_ready, timeout=15, message=f"Media playlist not ready: {pl_url}")
                pl_text = pl_body.decode()
                require("?session=" not in pl_text, f"Media playlist leaked ?session=: {pl_text}")
                require(pl_hdrs.get("cache-control") == "no-store", "Media playlist must return Cache-Control: no-store")

                # Viewer B hits micro-cache on media playlist
                s_pl_b, h_pl_b, _ = request_http(pl_url, token=viewer_b_jwt)
                require(s_pl_b == 200 and h_pl_b.get("x-cache-status") == "HIT", f"Expected HIT for Viewer B media playlist, got {s_pl_b} {h_pl_b.get('x-cache-status')}")

                init_match = re.search(r'#EXT-X-MAP:URI="([^"]+)"', pl_text)
                segs = [line.strip() for line in pl_text.splitlines() if line.strip() and not line.startswith("#")]
                require(init_match is not None and len(segs) > 0, f"Missing init/segments in {pl_url}")

                cur_init = urljoin(pl_url, init_match.group(1))
                cur_seg = urljoin(pl_url, segs[-1])
                init_url = init_url or cur_init
                seg_url = seg_url or cur_seg

                s_i1, h_i1, init_bytes = request_http(cur_init, token=viewer_a_jwt)
                s_i2, h_i2, init_bytes_b = request_http(cur_init, token=viewer_b_jwt)
                require(s_i1 == 200 and s_i2 == 200 and init_bytes == init_bytes_b, "Init fetch mismatch")
                require(h_i1.get("x-cache-status") == "MISS", f"Expected MISS on first init fetch, got {h_i1.get('x-cache-status')}")
                require(h_i2.get("x-cache-status") == "HIT", f"Expected HIT on second viewer init fetch, got {h_i2.get('x-cache-status')}")

                s_s1, h_s1, seg_bytes = request_http(cur_seg, token=viewer_a_jwt)
                s_s2, h_s2, seg_bytes_b = request_http(cur_seg, token=viewer_b_jwt)
                require(s_s1 == 200 and s_s2 == 200 and seg_bytes == seg_bytes_b, "Segment fetch mismatch")
                require(h_s1.get("x-cache-status") == "MISS", f"Expected MISS on first segment fetch, got {h_s1.get('x-cache-status')}")
                require(h_s2.get("x-cache-status") == "HIT", f"Expected HIT on second viewer segment fetch, got {h_s2.get('x-cache-status')}")
                require(h_s2.get("cache-control") == "no-store", "Segment must send Cache-Control: no-store to browsers")

                frag = Path(tmp) / f"frag-{len(codecs)}.mp4"
                frag.write_bytes(init_bytes + seg_bytes)
                probe = subprocess.run(
                    ["ffprobe", "-v", "error", "-show_entries", "stream=codec_name", "-of", "json", str(frag)],
                    capture_output=True,
                )
                require(probe.returncode == 0, "ffprobe failed on edge-served fragment")
                codecs.update(s["codec_name"] for s in json.loads(probe.stdout)["streams"])

            require({"h264", "aac"} <= codecs, f"Expected h264+aac codecs, got {codecs}")
            print("PASS: 4-stage-hls-clean-playlists-and-cross-viewer-cache-hit", flush=True)

            # 4. Worker Read JWT works across edge AND real media-worker FFmpeg ffconcat capture produces valid JPEG
            st_w, hdrs_w, _ = request_http(seg_url, token=worker_jwt)
            require(st_w == 200 and hdrs_w.get("x-cache-status") == "HIT", f"Worker Read JWT failed or missed cache: {st_w} {hdrs_w.get('x-cache-status')}")
            thumb_path = Path(tmp) / "thumb.jpg"
            ffconcat = (
                f"ffconcat version 1.0\n"
                f"file '{master_url}'\n"
                f"option headers 'Authorization: Bearer {worker_jwt}'\n"
                f"option live_start_index -1\n"
            )
            thumb_proc = subprocess.run(
                [
                    "ffmpeg", "-hide_banner", "-loglevel", "error", "-nostdin",
                    "-protocol_whitelist", "pipe,http,https,tcp,tls,crypto",
                    "-f", "concat", "-safe", "0", "-i", "pipe:0",
                    "-map", "0:v:0", "-an", "-sn", "-dn",
                    "-vf", "scale=640:360:force_original_aspect_ratio=decrease,pad=640:360:(ow-iw)/2:(oh-ih)/2:black,setsar=1",
                    "-frames:v", "1", "-y", str(thumb_path),
                ],
                input=ffconcat.encode(),
                capture_output=True,
                timeout=20,
            )
            require(thumb_proc.returncode == 0 and thumb_path.is_file() and thumb_path.read_bytes()[:3] == b"\xff\xd8\xff",
                    f"FFmpeg thumbnail capture via media-edge failed: rc={thumb_proc.returncode} stderr={thumb_proc.stderr.decode(errors='ignore')}")
            print("PASS: media-worker-read-jwt-cache-hit-and-ffmpeg-jpeg-capture", flush=True)

            # 5. Per-request JWT enforcement across ALL 4 stages (including cached init & segment!)
            wrong_path_jwt = fixture.issue(state, "read", f"live/{uuid4()}", 300)
            wrong_action_jwt = fixture.issue(state, "publish", live_path, 300)
            corrupt_jwt = fixture.corrupt_signature(viewer_a_jwt)
            expired_jwt = fixture.issue(state, "read", live_path, -5)
            alg_none_jwt = make_alg_none_token(live_path)
            wrong_iss_jwt = make_custom_token(state, {"iss": "wrong-issuer", "mediamtx_permissions": [{"action": "read", "path": live_path}]})
            wrong_aud_jwt = make_custom_token(state, {"aud": "wrong-audience", "mediamtx_permissions": [{"action": "read", "path": live_path}]})

            all_four_targets = [master_url, media_urls[0], media_urls[1], init_url, seg_url]
            for target in all_four_targets:
                # Missing token -> 401 + CORS preserved for allowed origin
                st_m, hdrs_m, _ = request_http(target, token=None, headers={"Origin": "http://localhost:5173"})
                require(st_m == 401, f"Expected 401 for missing token on {target}, got {st_m}")
                require(hdrs_m.get("access-control-allow-origin") == "http://localhost:5173", f"Missing ACAO on 401 for {target}")

                for label, bad_tok, expected_codes in [
                    ("corrupt", corrupt_jwt, (401,)),
                    ("alg-none", alg_none_jwt, (401,)),
                    ("wrong-iss", wrong_iss_jwt, (401,)),
                    ("wrong-aud", wrong_aud_jwt, (401,)),
                    ("expired", expired_jwt, (401,)),
                    ("wrong-path", wrong_path_jwt, (403,)),
                    ("wrong-action", wrong_action_jwt, (403,)),
                ]:
                    st_x, _, _ = request_http(target, token=bad_tok)
                    require(st_x in expected_codes, f"Expected {expected_codes} for {label} on {target}, got {st_x}")
            print("PASS: auth-enforced-before-cache-on-all-4-stages", flush=True)

            # 6. Short-lived JWT is accepted before expiry and strictly rejected after expiry (proves token_cache clamps TTL to exp)
            short_jwt = fixture.issue(state, "read", live_path, 2)
            st_before, _, _ = request_http(media_urls[0], token=short_jwt)
            require(st_before == 200, f"Short JWT failed before expiry: {st_before}")
            time.sleep(3.1)
            st_after_pl, _, _ = request_http(media_urls[0], token=short_jwt)
            st_after_seg, _, _ = request_http(seg_url, token=short_jwt)
            require(st_after_pl == 401 and st_after_seg == 401, f"Expired JWT was not rejected: pl={st_after_pl}, seg={st_after_seg}")
            print("PASS: short-lived-jwt-revoked-immediately-at-expiry", flush=True)

            # 7. Path, URI, CORS-on-HIT, claim-edge, & method isolation
            ingest_read_jwt = fixture.issue(state, "read", ingest_path, 300)
            st_ing, _, _ = request_http(f"{edge_base}/{ingest_path}/index.m3u8", token=ingest_read_jwt)
            require(st_ing == 404, f"Expected 404 for /ingest/* on edge, got {st_ing}")
            st_api, _, _ = request_http(f"{edge_base}/v3/info", token=viewer_a_jwt)
            require(st_api == 404, f"Expected 404 for /v3/info on edge, got {st_api}")
            st_post, hdrs_post, _ = request_http(master_url, method="POST", token=viewer_a_jwt, headers={"Origin": "http://localhost:5173"})
            require(st_post == 405 and hdrs_post.get("access-control-allow-origin") == "http://localhost:5173", f"Expected 405+ACAO for POST on edge, got {st_post}")

            # PCRE \z anchor blocks %0a newline injection; lowercase UUID blocks case-based cache bypass
            st_nl, _, _ = request_http(master_url + "%0a", token=viewer_a_jwt)
            require(st_nl == 404, f"Expected 404 for trailing %0a newline URI, got {st_nl}")
            st_upper, _, _ = request_http(f"{edge_base}/live/{session_id.upper()}/index.m3u8", token=viewer_a_jwt)
            require(st_upper == 404, f"Expected 404 for uppercase UUID cache-bypass URI, got {st_upper}")

            # Missing exp, future nbf, valid nbf within skew, array aud
            no_exp_jwt = make_custom_token(state, {"mediamtx_permissions": [{"action": "read", "path": live_path}]}, remove_claims=("exp",))
            future_nbf_jwt = make_custom_token(state, {"nbf": int(time.time()) + 60, "mediamtx_permissions": [{"action": "read", "path": live_path}]})
            skew_nbf_jwt = make_custom_token(state, {"nbf": int(time.time()) + 2, "mediamtx_permissions": [{"action": "read", "path": live_path}]})
            array_aud_jwt = make_custom_token(state, {"aud": ["other", fixture.AUDIENCE], "mediamtx_permissions": [{"action": "read", "path": live_path}]})
            require(request_http(seg_url, token=no_exp_jwt)[0] == 401, "Missing exp claim must be rejected")
            require(request_http(seg_url, token=future_nbf_jwt)[0] == 401, "Future nbf beyond skew must be rejected")
            require(request_http(seg_url, token=skew_nbf_jwt)[0] == 200, "nbf within 5s clock skew must be accepted")
            require(request_http(seg_url, token=array_aud_jwt)[0] == 200, "Array aud containing expected audience must be accepted")

            # Multi-origin CORS on cached HITs (second origin must get its own ACAO, untrusted must get none)
            st_o2, h_o2, _ = request_http(seg_url, token=viewer_b_jwt, headers={"Origin": "http://localhost:18082"})
            require(st_o2 == 200 and h_o2.get("x-cache-status") == "HIT" and h_o2.get("access-control-allow-origin") == "http://localhost:18082",
                    f"Second allowed origin failed CORS on cached HIT: {st_o2} {h_o2}")
            st_ou, h_ou, _ = request_http(seg_url, token=viewer_b_jwt, headers={"Origin": "http://untrusted.invalid"})
            require(st_ou == 200 and "access-control-allow-origin" not in h_ou, "Untrusted origin received ACAO on cached HIT")
            print("PASS: ingest-uri-claims-and-multi-origin-cors-isolation", flush=True)

            # 8. Origin only sees shared CDN session(s), zero per-viewer sessions
            st_sess, _, sess_raw = request_http("http://127.0.0.1:18997/v3/hls/sessions/list")
            require(st_sess == 200, f"Control API sessions/list failed: {st_sess}")
            sessions = json.loads(sess_raw).get("items", [])
            live_sessions = [item for item in sessions if item.get("path") == live_path]
            require(len(live_sessions) == 1 and live_sessions[0].get("isCDN") is True, f"Expected 1 shared CDN session on origin, got {live_sessions}")
            print("PASS: single-origin-cdn-session-verified", flush=True)

            # 9. Key rotation + immediate eviction of revoked kid + unknown-kid flood cooldown
            hits_before_rotation = jwks_hits["count"]
            require(1 <= hits_before_rotation <= 3, f"Expected JWKS cache reuse (1..3 hits), got {hits_before_rotation}")
            active_jwks["bytes"] = json.dumps(jwks_v2).encode()
            v2_jwt = make_custom_token(
                state_v2,
                {"mediamtx_permissions": [{"action": "read", "path": live_path}]},
                header_override={"kid": "stream-rs256-v2"},
            )
            st_v2, _, _ = request_http(seg_url, token=v2_jwt)
            require(st_v2 == 200, f"Rotated kid v2 JWT was not accepted: {st_v2}")
            # Fresh token signed by revoked kid-1 (not in token_cache) must now be rejected immediately!
            revoked_v1_jwt = fixture.issue(state, "read", live_path, 300, subject=str(uuid4()))
            st_rev, _, _ = request_http(seg_url, token=revoked_v1_jwt)
            require(st_rev == 401, f"Revoked kid v1 JWT should be rejected immediately after JWKS refresh, got {st_rev}")
            # Burst of 10 fake unknown kids must be absorbed by cooldown without hitting JWKS endpoint again!
            hits_after_rotation = jwks_hits["count"]
            for idx in range(10):
                fake_kid_jwt = make_custom_token(
                    state,
                    {"mediamtx_permissions": [{"action": "read", "path": live_path}]},
                    header_override={"kid": f"fake-kid-{idx}"},
                )
                require(request_http(seg_url, token=fake_kid_jwt)[0] == 401, "Fake kid must be rejected")
            require(jwks_hits["count"] == hits_after_rotation, f"Unknown-kid cooldown failed: hits jumped {hits_after_rotation} -> {jwks_hits['count']}")
            print(f"PASS: jwks-rotation-revocation-and-cooldown (total_hits={jwks_hits['count']})", flush=True)

            # 10. Upstream TCP keepalive pooling (10 MISSes -> 1 TCP connection to Origin)
            active_jwks["bytes"] = json.dumps(jwks_v1).encode()
            verify_origin_keepalive_pool(state, net_name, jwks_url, cdn_secret, pid)

            # 11. Edge CCU segment heartbeat batching, filtering, token_cache sub, and 503 isolation
            verify_ccu_segment_heartbeats(state, net_name, jwks_url, cdn_secret, pid)
            print("ALL MEDIA-EDGE E2E CHECKS PASSED", flush=True)
        finally:
            if ff:
                ff.terminate()
                try:
                    ff.wait(timeout=4)
                except subprocess.TimeoutExpired:
                    ff.kill()
            subprocess.run(["docker", "rm", "-f", edge_name, origin_name], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            subprocess.run(["docker", "network", "rm", net_name], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            jwks_server.shutdown()


if __name__ == "__main__":
    run_suite()
