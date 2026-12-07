# HLS Edge CDN vs Legacy Direct Origin — 200-VU Benchmark

`200` concurrent viewers · `1280×720@30fps` (`2.704 Mbps` CBR) · `60s` steady-state · Isolated Docker A/B · `0.0%` errors (`PASS`)

## 1. Key Results (Side-by-Side)

| Metric | Legacy Direct Origin | Edge CDN | Change |
| --- | ---: | ---: | ---: |
| **Origin Egress (`eth0` TX)** | `544.213 Mbps` (`3,892.81 MiB`) | `2.766 Mbps` (`19.788 MiB`) | **−99.49% (196.73×)** |
| **Edge Viewer Egress (`eth0` TX)** | — | `545.465 Mbps` (`3,901.82 MiB`) | Offloaded to Edge |
| **Origin Requests / Total Reqs** | `35,968 / 35,968` | `120 / 35,958` | **−99.67%** (`99.5%` `.mp4` HIT) |
| **Origin HLS Sessions** | `200` viewer | `1` CDN | **200 → 1** |
| **Origin `:8888` TCP Max** | `200` | `10` | **−95.0%** |
| **Origin CPU% (Total CPU%)** | `18.98%` (`18.98%`) | `2.29%` (`12.92%`) | **−87.9%** (`−31.9%` total) |
| **Segment Latency (`p95` / `p99`)** | `45.96 / 291.62 ms` | `23.21 / 32.38 ms` | **2.0× / 9.0× faster** |
| **HTTP / Network Errors** | `0` (`0.0%`) | `0` (`0.0%`) | `PASS` |

## 2. Detailed Metrics by Case

### Case A — Legacy Direct Origin (`1` container: `media-server`)

| Metric | Measured Value |
| --- | --- |
| Origin Kernel TX (`eth0`) | `544.213 Mbps` (`3,892.81 MiB` in `60.005s`) |
| Client Payload Received (`k6`) | `541.31 Mbps` (`3,871.75 MiB`) |
| Total Steady Requests | `35,968` (`23,990` `.m3u8` + `11,978` `.mp4`) |
| Requests Hitting Origin | `35,968` (`100.0%`) |
| HLS Sessions (`Viewer / Probe / CDN`) | `200 / 0 / 0` |
| Origin `:8888` TCP `ESTABLISHED` Max | `200` |
| Container CPU% (`60s` avg, of 1 vCPU) | `18.98%` |
| Peak Container RAM | `83.94 MiB` |
| Segment Latency (`p50 / p95 / p99`) | `7.02 / 45.96 / 291.62 ms` |
| Playlist Latency (`p50 / p95 / p99`) | `1.44 / 7.57 / 23.21 ms` |
| Errors | `0` (`0.0%`) |

### Case B — Edge CDN (`2` containers: `media-edge` + private `media-server`)

| Metric | Measured Value |
| --- | --- |
| Origin Kernel TX (`eth0`) | `2.766 Mbps` (`19.788 MiB` in `60.004s`) |
| Edge Viewer Kernel TX (`eth0`) | `545.465 Mbps` (`3,901.82 MiB` in `60.005s`) |
| Client Payload Received (`k6`) | `541.513 Mbps` (`3,873.20 MiB`) |
| Total Steady Requests | `35,958` (`23,976` `.m3u8` + `11,982` `.mp4`) |
| Requests Hitting Origin | `120` (`0.33%` — `60` `.m3u8` + `60` `.mp4`) |
| Cache Status Breakdown | `35,776` `HIT` · `62` `STALE/UPDATING` · `120` `MISS/EXPIRED` (`100%` coverage) |
| `.mp4` Strict Cache HIT | `99.5%` (`11,922 / 11,982`) |
| HLS Sessions (`Viewer / Probe / CDN`) | `0 / 0 / 1` |
| Origin `:8888` TCP `ESTABLISHED` Max | `10` (keepalive pool) |
| Container CPU% (`60s` avg, of 1 vCPU) | `2.29%` origin + `10.63%` edge = **`12.92%` total** |
| Peak Container RAM | `92.48 MiB` origin + `78.42 MiB` edge |
| Segment Latency (`p50 / p95 / p99`) | `5.91 / 23.21 / 32.38 ms` |
| Playlist Latency (`p50 / p95 / p99`) | `1.29 / 5.72 / 8.58 ms` |
| Errors | `0` (`0.0%`) |

## 3. Architecture & Tech Stack

| Aspect | Legacy Direct Origin | Edge CDN |
| --- | --- | --- |
| **Playback Endpoint** | `media-server` (`MediaMTX :8888`) public | `media-edge` (`OpenResty :8888`) public; origin private |
| **Auth & Session** | Per-viewer HLS session (`302 ?cookieCheck=1` / `?session=`) | Stateless **RS256/JWKS** JWT (Lua), no redirect |
| **Caching** | None | `256m` `tmpfs` RAM cache, `proxy_cache_lock on`, `use_stale updating` |
| **Cache TTLs** | — | `index.m3u8`: `3s` · `*_stream.m3u8`: `1s` · `*.mp4`: `60s` |
| **Origin Pull** | Direct per viewer (`O(N)`) | Shared `hlsCDNSecret` session + keepalive pool (`O(1)`) |

## 4. Test Setup & Notes

| Parameter | Configuration |
| --- | --- |
| **Ingest (`ffmpeg` ≈ OBS)** | `12s` `1280×720@30fps` H.264/AAC CBR clip (`2.704 Mbps`, GOP `2s`), looped via `-re -c copy` |
| **Viewers (`k6` ≈ `hls.js`)** | `200` VUs, `200` distinct RS256 JWTs, `1.0s` poll, `responseType: 'binary'` (chunked `.mp4`) |
| **Window** | `10s` warm-up + `60s` steady-state (`12s` `gracefulStop`), synced via `/bench/start` |
| **Isolation** | Fresh Docker network/containers per run, mock JWKS, `CCU=false`, all 4 hooks cleared, legacy probe kicked |
| **Telemetry** | Kernel `eth0` TX, cgroup `usage_usec` / `memory.current`, `/proc/net/tcp* :22B8` |

- `TX Mbps` and `CPU%` are **single-run `60s` averages** (not multi-run `p50`/`p95`). Latency percentiles use `11,978` (legacy) and `11,982` (edge) `.mp4` requests.
- Both servers run in **separate containers** on a single local host (no CPU cap; no WAN latency).
- Evidence: `.local/streaming/benchmarks/fix-verify/benchmark-20261203-083232.{md,json}`. Post-hardening suite: **86/86** tests passing (`19` benchmark tests, `3` `k6` HTTP mock tests).

## 5. Reproduce & References

```sh
python3 -m unittest discover -s scripts/testing/streaming -p 'test_*.py' -v
python3 scripts/testing/streaming/benchmark_hls_edge.py --modes both --vus 200 --warmup 10 --duration 60
```

[benchmark_hls_edge.py](../../scripts/testing/streaming/benchmark_hls_edge.py) · [benchmark_hls_viewer.js](../../scripts/testing/streaming/benchmark_hls_viewer.js) · [test_benchmark_hls_edge.py](../../scripts/testing/streaming/test_benchmark_hls_edge.py) · [media-edge/nginx.conf](../../media-edge/nginx.conf) · [README.md](../../scripts/testing/streaming/README.md)
