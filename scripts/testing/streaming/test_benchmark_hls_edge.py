from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import threading
import time
import unittest

import benchmark_hls_edge as bench


class BenchmarkHelpersTest(unittest.TestCase):
    def test_parse_vu_list_deduplicates_preserving_order(self):
        self.assertEqual(bench.parse_vu_list("50, 200,50, 500"), [50, 200, 500])
        with self.assertRaises(ValueError):
            bench.parse_vu_list("0")
        with self.assertRaises(ValueError):
            bench.parse_vu_list(" , ")

    def test_strip_edge_mediamtx_options_keeps_other_settings(self):
        sample = (
            "hlsVariant: fmp4\n"
            "hlsAlwaysRemux: true\n"
            'hlsCDNSecret: "secret"\n'
            "hlsAllowOrigins: ['http://localhost:5173']\n"
        )
        stripped = bench.strip_edge_mediamtx_options(sample)
        self.assertNotIn("hlsAlwaysRemux", stripped)
        self.assertNotIn("hlsCDNSecret", stripped)
        self.assertIn("hlsVariant: fmp4\n", stripped)
        self.assertIn("hlsAllowOrigins: ['http://localhost:5173']\n", stripped)

    def test_provision_benchmark_paths_clears_and_verifies_all_four_hooks(self):
        sent_posts = {}
        effective_cfg = {}

        def fake_fetch(url, method="GET", payload=None, **_kwargs):
            if method == "POST" and "/v3/config/paths/add/" in url:
                name = url.split("/v3/config/paths/add/", 1)[1]
                sent_posts[name] = payload
                effective_cfg[name] = dict(payload)
                return 200, None
            if method == "GET" and "/v3/config/paths/get/" in url:
                name = url.split("/v3/config/paths/get/", 1)[1]
                return 200, effective_cfg.get(name)
            return 404, None

        res = bench.provision_benchmark_paths("ingest/k1", "live/s1", "relay.jwt", fetch_json=fake_fetch)
        self.assertEqual(res, {"ingest_hooks_cleared": True, "live_hooks_cleared": True})
        for path_name in ("ingest/k1", "live/s1"):
            for hook in bench.HOOK_FIELDS:
                self.assertIn(hook, sent_posts[path_name])
                self.assertEqual(sent_posts[path_name][hook], "")

        # Inherited non-empty hook must fail verification.
        effective_cfg["ingest/k1"]["runOnOnline"] = "/usr/local/bin/media-hook hook online"
        with self.assertRaises(RuntimeError):
            bench.verify_path_hooks_cleared("ingest/k1", fetch_json=fake_fetch)

        effective_cfg["live/s1"]["runOnRead"] = "python3 /hooks/viewer_hook.py read"
        with self.assertRaises(RuntimeError):
            bench.verify_path_hooks_cleared("live/s1", fetch_json=fake_fetch)

    def test_scan_origin_logs_for_callbacks_detects_and_redacts(self):
        logs = (
            "INF [HLS] listener opened on :8888\n"
            "Media callback unavailable; eventId=1234 url=http://host.docker.internal:8082/stream?token=secret\n"
        )
        matches = bench.scan_origin_logs_for_callbacks(logs)
        self.assertEqual(len(matches), 1)
        self.assertIn("Media callback unavailable", matches[0])
        self.assertNotIn("secret", matches[0])
        self.assertEqual(bench.scan_origin_logs_for_callbacks("INF [RTMP] listener opened"), [])

    def test_raw_telemetry_shell_pipeline_cgroup_v2_and_tcp_hex(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            eth0_stats = root / "net/eth0/statistics"
            eth0_stats.mkdir(parents=True)
            (eth0_stats / "tx_bytes").write_text("4098521549\n")
            (eth0_stats / "rx_bytes").write_text("64652770\n")

            cpu_stat = root / "cpu.stat"
            cpu_stat.write_text("usage_usec 12345678\nuser_usec 9000000\nsystem_usec 3345678\n")
            mem_cur = root / "memory.current"
            mem_cur.write_text("82116608\n")

            proc_tcp = root / "tcp"
            # Port 8888 = 0x22B8, state 01 = ESTABLISHED, state 0A = LISTEN; 1F90 = 8080 ignored.
            proc_tcp.write_text(
                "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt uid timeout inode\n"
                "   0: 00000000:22B8 00000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 100\n"
                "   1: 0A000002:22B8 0A000003:9C40 01 00000000:00000000 00:00000000 00000000 0 0 101\n"
                "   2: 0A000002:1F90 0A000003:9C41 01 00000000:00000000 00:00000000 00000000 0 0 102\n"
            )
            proc_tcp6 = root / "tcp6"
            proc_tcp6.write_text(
                "  sl  local_address                         remote_address                        st\n"
                "   0: 00000000000000000000FFFF0A000002:22B8 00000000000000000000FFFF0A000004:9C42 01\n"
            )

            env = dict(
                os.environ,
                BENCH_NET_DIR=str(root / "net"),
                BENCH_CGROUP_V2_CPU=str(cpu_stat),
                BENCH_CGROUP_V2_MEM=str(mem_cur),
                BENCH_CGROUP_V1_CPU=str(root / "missing_v1_cpu"),
                BENCH_CGROUP_V1_MEM=str(root / "missing_v1_mem"),
                BENCH_PROC_TCP=str(proc_tcp),
                BENCH_PROC_TCP6=str(proc_tcp6),
            )
            proc = subprocess.run(["sh", "-c", bench.CONTAINER_TELEMETRY_CMD], env=env, capture_output=True, text=True, check=True)
            parsed = bench.parse_container_telemetry(proc.stdout)
            self.assertTrue(parsed["valid"], parsed)
            self.assertEqual(parsed["values"]["tx_bytes"], 4098521549)
            self.assertEqual(parsed["values"]["rx_bytes"], 64652770)
            self.assertEqual(parsed["values"]["cpu_usec"], 12345678)
            self.assertEqual(parsed["values"]["mem_bytes"], 82116608)
            self.assertEqual(parsed["values"]["tcp_8888_estab"], 2)

    def test_raw_telemetry_shell_pipeline_cgroup_v1_and_missing_values(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            eth0_stats = root / "net/eth0/statistics"
            eth0_stats.mkdir(parents=True)
            (eth0_stats / "tx_bytes").write_text("5000000\n")
            (eth0_stats / "rx_bytes").write_text("1000000\n")
            v1_cpu = root / "cpuacct.usage"
            v1_cpu.write_text("9500000000\n")  # 9,500,000 usec
            v1_mem = root / "memory.usage_in_bytes"
            v1_mem.write_text("52428800\n")
            proc_tcp = root / "tcp"
            proc_tcp.write_text("  sl  local_address rem_address st\n")

            env = dict(
                os.environ,
                BENCH_NET_DIR=str(root / "net"),
                BENCH_CGROUP_V2_CPU=str(root / "missing_v2_cpu"),
                BENCH_CGROUP_V2_MEM=str(root / "missing_v2_mem"),
                BENCH_CGROUP_V1_CPU=str(v1_cpu),
                BENCH_CGROUP_V1_MEM=str(v1_mem),
                BENCH_PROC_TCP=str(proc_tcp),
                BENCH_PROC_TCP6=str(root / "missing_tcp6"),
            )
            proc = subprocess.run(["sh", "-c", bench.CONTAINER_TELEMETRY_CMD], env=env, capture_output=True, text=True, check=True)
            parsed = bench.parse_container_telemetry(proc.stdout)
            self.assertTrue(parsed["valid"], parsed)
            self.assertEqual(parsed["values"]["cpu_usec"], 9500000)
            self.assertEqual(parsed["values"]["mem_bytes"], 52428800)
            self.assertEqual(parsed["values"]["tcp_8888_estab"], 0)

            # Missing required telemetry must NOT default to zero.
            incomplete = bench.parse_container_telemetry("rx_bytes=100\ncpu_usec=50\n")
            self.assertFalse(incomplete["valid"])
            self.assertIn("tx_bytes", incomplete["missing_keys"])

    def test_fake_clock_asymmetric_docker_delays_normalize_per_container(self):
        # Reproduce asymmetric 2s snapshot delays across origin [12,72] and edge [14,74] (outer 64s)
        # while true rate is 8 Mbps (60_000_000 bytes in 60s) and true CPU is 10% (6_000_000 usec in 60s).
        tel_t0 = bench.parse_container_telemetry("tx_bytes=1000000\nrx_bytes=100000\ncpu_usec=500000\nmem_bytes=20971520\ntcp_8888_estab=1\n")
        tel_t1 = bench.parse_container_telemetry("tx_bytes=61000000\nrx_bytes=1100000\ncpu_usec=6500000\nmem_bytes=41943040\ntcp_8888_estab=1\n")

        w0_ms = 10_000.0
        w1_ms = 70_000.0
        origin_t0 = bench.make_timed_snapshot(tel_t0, 11.95, 12.05, 11_950.0, 12_050.0)
        origin_t1 = bench.make_timed_snapshot(tel_t1, 71.95, 72.05, 71_950.0, 72_050.0)
        edge_t0 = bench.make_timed_snapshot(tel_t0, 13.95, 14.05, 13_950.0, 14_050.0)
        edge_t1 = bench.make_timed_snapshot(tel_t1, 73.95, 74.05, 73_950.0, 74_050.0)

        origin_stats = bench.compute_interval_stats(origin_t0, origin_t1)
        edge_stats = bench.compute_interval_stats(edge_t0, edge_t1)
        self.assertTrue(origin_stats["valid"])
        self.assertTrue(edge_stats["valid"])
        self.assertEqual(origin_stats["tx_mbps"], 8.0)
        self.assertEqual(origin_stats["avg_cpu_pct"], 10.0)
        self.assertEqual(edge_stats["tx_mbps"], 8.0)
        self.assertEqual(edge_stats["avg_cpu_pct"], 10.0)

        # Drift of +2000ms and +4000ms against [10s, 70s] must be flagged invalid under 1500ms tolerance.
        windows, reasons = bench.evaluate_window_alignment(
            warmup_s=10,
            duration_s=60,
            window_start_epoch_ms=w0_ms,
            window_end_epoch_ms=w1_ms,
            k6_clocks={"setup_done_epoch_ms": 0.0, "scenario_start_epoch_ms": 10.0, "teardown_epoch_ms": 75_000.0},
            k6_exited_before_t1=False,
            origin_t0=origin_t0,
            origin_t1=origin_t1,
            edge_t0=edge_t0,
            edge_t1=edge_t1,
            max_clock_drift_ms=1500.0,
            max_snapshot_ms=2000.0,
        )
        self.assertIn("origin_clock_drift_exceeded", reasons)
        self.assertIn("edge_clock_drift_exceeded", reasons)
        self.assertEqual(windows["origin"]["start_drift_ms"], 2000.0)
        self.assertEqual(windows["edge"]["end_drift_ms"], 4000.0)

        # Slow stalled snapshot (2.5s snap duration) even inside drift tolerance is flagged invalid.
        stalled_t0 = bench.make_timed_snapshot(tel_t0, 9.0, 11.5, 9_000.0, 11_500.0)
        clean_t1 = bench.make_timed_snapshot(tel_t1, 70.0, 70.1, 70_000.0, 70_100.0)
        _, stall_reasons = bench.evaluate_window_alignment(
            warmup_s=10,
            duration_s=60,
            window_start_epoch_ms=w0_ms,
            window_end_epoch_ms=w1_ms,
            k6_clocks={"setup_done_epoch_ms": 0.0, "scenario_start_epoch_ms": 10.0, "teardown_epoch_ms": 71_000.0},
            k6_exited_before_t1=False,
            origin_t0=stalled_t0,
            origin_t1=clean_t1,
            max_clock_drift_ms=1500.0,
            max_snapshot_ms=2000.0,
        )
        self.assertIn("origin_snapshot_stalled", stall_reasons)

    def test_window_alignment_flags_setup_delay_early_exit_and_overrun(self):
        tel = bench.parse_container_telemetry("tx_bytes=10\nrx_bytes=10\ncpu_usec=10\nmem_bytes=10\ntcp_8888_estab=1\n")
        t0 = bench.make_timed_snapshot(tel, 10.0, 10.1, 10_000.0, 10_100.0)
        t1 = bench.make_timed_snapshot(tel, 70.5, 70.6, 70_500.0, 70_600.0)

        windows, reasons = bench.evaluate_window_alignment(
            warmup_s=10,
            duration_s=60,
            window_start_epoch_ms=10_000.0,
            window_end_epoch_ms=70_000.0,
            k6_clocks={"setup_done_epoch_ms": 0.0, "scenario_start_epoch_ms": 11_200.0, "teardown_epoch_ms": 70_200.0},
            k6_exited_before_t1=True,
            origin_t0=t0,
            origin_t1=t1,
            max_clock_drift_ms=1500.0,
            max_snapshot_ms=2000.0,
        )
        self.assertEqual(windows["k6"]["setup_to_scenario_skew_ms"], 11_200.0)
        self.assertIn("setup_delay_exceeded_warmup", reasons)
        self.assertIn("k6_exited_before_window_end", reasons)
        self.assertIn("origin_sampling_overrun_past_k6_teardown", reasons)

    def test_classify_hls_sessions_and_cleanup_only_legacy_probe(self):
        sessions = [
            {"id": "probe-1", "path": "live/s1", "user": bench.PROBE_SUBJECT, "isCDN": False},
            {"id": "viewer-1", "path": "live/s1", "user": "u-1", "isCDN": False},
            {"id": "cdn-1", "path": "live/s1", "user": "cdn", "isCDN": True},
            {"id": "other-stream", "path": "live/other", "user": bench.PROBE_SUBJECT, "isCDN": False},
        ]
        classified = bench.classify_hls_sessions(sessions, "live/s1", bench.PROBE_SUBJECT)
        self.assertEqual(classified["viewer_sessions"], 1)
        self.assertEqual(classified["probe_sessions"], 1)
        self.assertEqual(classified["cdn_sessions"], 1)

        kicked = []
        state = list(sessions)

        def fake_fetch(url, method="GET", **_kwargs):
            if "/v3/hls/sessions/list" in url:
                return 200, {"itemCount": len(state), "pageCount": 1, "items": list(state)}
            if "/v3/hls/sessions/kick/" in url and method == "POST":
                sid = url.split("/v3/hls/sessions/kick/", 1)[1]
                kicked.append(sid)
                state[:] = [item for item in state if item["id"] != sid]
                return 200, {"status": "ok"}
            return 404, None

        cleanup = bench.cleanup_legacy_probe_sessions("live/s1", bench.PROBE_SUBJECT, fetch_json=fake_fetch)
        self.assertEqual(kicked, ["probe-1"])
        self.assertEqual(cleanup, {"kicked": 1, "remaining_probe_sessions": 0})
        remaining = bench.classify_hls_sessions(state, "live/s1", bench.PROBE_SUBJECT)
        self.assertEqual(remaining["viewer_sessions"], 1)
        self.assertEqual(remaining["cdn_sessions"], 1)
        self.assertEqual(remaining["probe_sessions"], 0)

    def test_cache_classification_matrix_and_terminology(self):
        mixed = {
            "metrics": {
                "steady_reqs": {"values": {"count": 100}},
                "steady_playlist_reqs": {"values": {"count": 60}},
                "steady_segment_reqs": {"values": {"count": 40}},
                "steady_errors": {"values": {"count": 3}},
                "steady_pl_errors": {"values": {"count": 1}},
                "steady_seg_errors": {"values": {"count": 2}},
                "steady_network_errors": {"values": {"count": 1}},
                "steady_seg_network_errors": {"values": {"count": 1}},
                "steady_active_vus": {"values": {"count": 10}},
                "steady_client_payload_bytes": {"values": {"count": 20_000_000}},
                "steady_segment_payload_bytes": {"values": {"count": 19_900_000}},
                "steady_playlist_ms": {"values": {"avg": 2.0, "med": 1.5, "p(95)": 4.0, "p(99)": 6.0, "max": 8.0}},
                "steady_segment_ms": {"values": {"avg": 4.0, "med": 3.0, "p(95)": 9.0, "p(99)": 12.0, "max": 15.0}},
                # 80 HIT, 8 STALE/UPDATING, 7 MISS/EXPIRED (incl 1 non-200 error), 2 BYPASS, 1 unknown, 1 no-header, 1 net-err = 100
                "steady_cache_hit": {"values": {"count": 80}},
                "steady_cache_stale_or_updating": {"values": {"count": 8}},
                "steady_cache_miss_or_expired": {"values": {"count": 7}},
                "steady_cache_bypass_or_revalidated": {"values": {"count": 2}},
                "steady_cache_no_header": {"values": {"count": 1}},
                "steady_cache_unknown": {"values": {"count": 1}},
                "steady_pl_cache_hit": {"values": {"count": 50}},
                "steady_pl_cache_stale_or_updating": {"values": {"count": 5}},
                "steady_pl_cache_miss_or_expired": {"values": {"count": 4}},
                "steady_pl_cache_bypass_or_revalidated": {"values": {"count": 1}},
                "steady_seg_cache_hit": {"values": {"count": 30}},
                "steady_seg_cache_stale_or_updating": {"values": {"count": 3}},
                "steady_seg_cache_miss_or_expired": {"values": {"count": 3}},
                "steady_seg_cache_bypass_or_revalidated": {"values": {"count": 1}},
                "steady_seg_cache_no_header": {"values": {"count": 1}},
                "steady_seg_cache_unknown": {"values": {"count": 1}},
            }
        }
        summary = bench.summarize_k6_metrics(mixed, "edge", duration_s=60.0)
        ov = summary["cache"]["overall"]
        seg = summary["cache"]["segment"]
        self.assertEqual(ov["header_coverage_pct"], 97.0)
        # Strict HIT is 80%, distinct from Cache-Served 88% (and unknowns are NOT treated as offloaded).
        self.assertEqual(ov["strict_hit_pct"], 80.0)
        self.assertEqual(ov["stale_or_updating_pct"], 8.0)
        self.assertEqual(ov["cache_served_pct"], 88.0)
        self.assertEqual(ov["est_origin_fetches"], 9)
        self.assertEqual(ov["est_origin_offload_pct"], 88.0)
        # Segment coverage = (30+3+3+1) / 40 = 92.5% < 95% -> segment ratios unavailable (None)!
        self.assertEqual(seg["header_coverage_pct"], 92.5)
        self.assertIsNone(seg["strict_hit_pct"])
        self.assertIsNone(seg["est_origin_fetches"])

    def test_invalid_runs_reject_empty_summaries_bad_ingest_and_suppress_ab_savings(self):
        empty_k6 = bench.summarize_k6_metrics({}, "edge", duration_s=60.0)
        self.assertFalse(empty_k6["valid"])
        self.assertIsNone(empty_k6["error_rate_pct"])
        self.assertIsNone(empty_k6["segment_ms"]["p95"])
        self.assertIsNone(empty_k6["bytes"]["steady_client_payload_bytes"])
        self.assertIn("zero_steady_requests", empty_k6["invalid_reasons"])

        # 10 VU healthy edge run (~90% strict HIT) must remain valid!
        tel0 = bench.make_timed_snapshot(
            bench.parse_container_telemetry("tx_bytes=0\nrx_bytes=0\ncpu_usec=0\nmem_bytes=1000\ntcp_8888_estab=1\n"),
            10.0, 10.05, 10_000.0, 10_050.0,
        )
        tel1 = bench.make_timed_snapshot(
            bench.parse_container_telemetry("tx_bytes=5500000\nrx_bytes=1000\ncpu_usec=500000\nmem_bytes=1000\ntcp_8888_estab=1\n"),
            25.0, 25.05, 25_000.0, 25_050.0,
        )
        healthy_edge_stats = bench.compute_interval_stats(tel0, tel1)
        smoke_k6 = bench.summarize_k6_metrics({
            "metrics": {
                "steady_reqs": {"values": {"count": 450}},
                "steady_playlist_reqs": {"values": {"count": 300}},
                "steady_segment_reqs": {"values": {"count": 150}},
                "steady_errors": {"values": {"count": 0}},
                "steady_active_vus": {"values": {"count": 10}},
                "steady_client_payload_bytes": {"values": {"count": 50_000_000}},
                "steady_segment_payload_bytes": {"values": {"count": 49_800_000}},
                "steady_playlist_ms": {"values": {"avg": 1.0, "med": 1.0, "p(95)": 2.0, "p(99)": 3.0, "max": 4.0}},
                "steady_segment_ms": {"values": {"avg": 2.0, "med": 2.0, "p(95)": 4.0, "p(99)": 5.0, "max": 6.0}},
                "steady_cache_hit": {"values": {"count": 418}},
                "steady_cache_miss_or_expired": {"values": {"count": 32}},
                "steady_seg_cache_hit": {"values": {"count": 135}},
                "steady_seg_cache_miss_or_expired": {"values": {"count": 15}},
            }
        }, "edge", duration_s=15.0)
        self.assertTrue(smoke_k6["valid"])

        smoke_validity = bench.evaluate_run_validity(
            mode="edge",
            target_vus=10,
            origin_stats=healthy_edge_stats,
            edge_stats=healthy_edge_stats,
            k6_stats=smoke_k6,
            window_reasons=[],
            ingest_info={"online_start": True, "online_end": True, "online_sampled_all": True, "bytes_delta": 5000000, "ffmpeg_alive": True},
            hooks_cleared=True,
            origin_callback_logs=[],
            legacy_probe_cleanup=None,
            mediamtx_info={"viewer_sessions_max": 0, "probe_sessions_max": 0, "cdn_sessions_max": 1},
        )
        self.assertTrue(smoke_validity["valid"], smoke_validity)

        # Dead FFmpeg & zero ingest progress must fail validity and suppress A/B speedup.
        bad_validity = bench.evaluate_run_validity(
            mode="legacy",
            target_vus=10,
            origin_stats=healthy_edge_stats,
            edge_stats=None,
            k6_stats=smoke_k6,
            window_reasons=[],
            ingest_info={"online_start": True, "online_end": False, "online_sampled_all": False, "bytes_delta": 0, "ffmpeg_alive": False},
            hooks_cleared=False,
            origin_callback_logs=["Media callback unavailable"],
            legacy_probe_cleanup={"kicked": 0, "remaining_probe_sessions": 1},
            mediamtx_info={"viewer_sessions_max": 9, "probe_sessions_max": 1, "cdn_sessions_max": 0},
        )
        self.assertFalse(bad_validity["valid"])
        for expected in ("ffmpeg_dead", "ingest_unhealthy", "ingest_no_byte_progress", "hooks_not_cleared", "backend_callback_detected", "lingering_legacy_probe_session"):
            self.assertIn(expected, bad_validity["reasons"])

        comp = bench.build_comparison_rows([
            {"mode": "legacy", "vus": 10, "validity": bad_validity, "origin": healthy_edge_stats, "edge": None, "k6": smoke_k6, "mediamtx": {"viewer_sessions_max": 10, "cdn_sessions_max": 0}},
            {"mode": "edge", "vus": 10, "validity": smoke_validity, "origin": healthy_edge_stats, "edge": healthy_edge_stats, "k6": smoke_k6, "mediamtx": {"viewer_sessions_max": 0, "cdn_sessions_max": 1}},
        ])
        self.assertFalse(comp[0]["comparison_valid"])
        self.assertIsNone(comp[0]["origin_egress_reduction_pct"])
        md = bench.render_markdown_report({
            "meta": {
                "generated_at": "2026-12-03T08:00:00Z", "git_branch": "refactor/hls-edge-cdn", "git_commit": "abc",
                "resolution": "1280x720", "fps": 30, "source_bitrate_mbps": 2.7, "clip_seconds": 12,
                "warmup_s": 5, "duration_s": 15, "poll_interval_s": 1.0, "max_clock_drift_ms": 1500.0,
                "origin_cpus": None, "edge_cpus": None,
            },
            "runs": [
                {"mode": "legacy", "vus": 10, "validity": bad_validity, "origin": healthy_edge_stats, "edge": None, "k6": empty_k6, "mediamtx": {"viewer_sessions_max": 9, "probe_sessions_max": 1, "cdn_sessions_max": 0}},
                {"mode": "edge", "vus": 10, "validity": smoke_validity, "origin": healthy_edge_stats, "edge": healthy_edge_stats, "k6": smoke_k6, "mediamtx": {"viewer_sessions_max": 0, "probe_sessions_max": 0, "cdn_sessions_max": 1}},
            ],
            "comparisons": comp,
        })
        self.assertIn("INVALID", md)
        self.assertIn("N/A", md)

    def test_list_all_hls_sessions_paginates_across_multiple_pages(self):
        pages = {
            0: {"itemCount": 2, "pageCount": 2, "items": [{"id": "s1", "isCDN": False}]},
            1: {"itemCount": 2, "pageCount": 2, "items": [{"id": "s2", "isCDN": True}]},
        }

        def fake_fetch(url, **_kwargs):
            page = int(url.split("page=")[1].split("&")[0])
            return 200, pages[page]

        sessions = bench.list_all_hls_sessions(fetch_json=fake_fetch)
        self.assertEqual([item["id"] for item in sessions], ["s1", "s2"])

    def test_try_read_telemetry_ignores_transient_docker_timeout(self):
        def slow_reader(_name):
            raise subprocess.TimeoutExpired(cmd="docker exec", timeout=15)

        self.assertIsNone(bench.try_read_telemetry("origin", reader=slow_reader))

    @unittest.skipUnless(shutil.which("k6"), "k6 binary is required for viewer script mock test")
    def test_k6_legacy_mock_query_session_and_rolling_segments(self):
        session_id = "11111111-1111-4111-8111-111111111111"
        auth_headers = []
        phase_lock = threading.Lock()
        phase_ts = {"window_start_ms": None}
        seg_downloads = {"video1_seg1.mp4": 0, "video1_seg2.mp4": 0, "video1_seg3.mp4": 0}
        seg_payload = b"fmp4_legacy_seg_" * 4500  # 72,000 bytes (no Content-Length chunked)

        class LegacyMockHandler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *_args):
                pass

            def do_POST(self):
                length = int(self.headers.get("Content-Length", "0") or "0")
                raw = self.rfile.read(length) if length else b""
                if self.path == "/bench/start":
                    if raw:
                        payload = json.loads(raw.decode())
                        with phase_lock:
                            phase_ts["window_start_ms"] = payload["windowStartMs"]
                    self.send_response(200)
                    self.send_header("Content-Length", "0")
                    self.end_headers()
                    return
                self.send_response(404)
                self.send_header("Content-Length", "0")
                self.end_headers()

            def do_GET(self):
                auth = self.headers.get("Authorization")
                auth_headers.append(auth)
                sess = "s-tok1" if auth == "Bearer tok.secret.1" else "s-tok2"

                if self.path == f"/live/{session_id}/index.m3u8":
                    self.send_response(302)
                    self.send_header("Location", f"/live/{session_id}/index.m3u8?cookieCheck=1")
                    self.send_header("Content-Length", "0")
                    self.end_headers()
                    return
                if self.path == f"/live/{session_id}/index.m3u8?cookieCheck=1":
                    body = f"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2500000\nvideo1_stream.m3u8?session={sess}\n".encode()
                    self.send_response(200)
                    self.send_header("Content-Length", str(len(body)))
                    self.end_headers()
                    self.wfile.write(body)
                    return
                if f"video1_stream.m3u8?session={sess}" in self.path:
                    with phase_lock:
                        w0 = phase_ts["window_start_ms"]
                    now = time.time() * 1000.0
                    lines = [
                        "#EXTM3U",
                        "#EXT-X-TARGETDURATION:2",
                        f'#EXT-X-MAP:URI="video1_init.mp4?session={sess}"',
                        "#EXTINF:2.0,",
                        f"video1_seg0.mp4?session={sess}",
                        "#EXTINF:2.0,",
                        f"video1_seg1.mp4?session={sess}",
                    ]
                    if w0 is not None and now >= w0 + 100:
                        lines.extend(["#EXTINF:2.0,", f"video1_seg2.mp4?session={sess}"])
                    if w0 is not None and now >= w0 + 700:
                        lines.extend(["#EXTINF:2.0,", f"video1_seg3.mp4?session={sess}"])
                    body = ("\n".join(lines) + "\n").encode()
                    self.send_response(200)
                    self.send_header("Content-Length", str(len(body)))
                    self.end_headers()
                    self.wfile.write(body)
                    return
                if f"?session={sess}" in self.path and ".mp4" in self.path:
                    for key in seg_downloads:
                        if key in self.path:
                            seg_downloads[key] += 1
                    self.send_response(200)
                    self.send_header("Transfer-Encoding", "chunked")
                    self.end_headers()
                    self.wfile.write(f"{len(seg_payload):x}\r\n".encode() + seg_payload + b"\r\n0\r\n\r\n")
                    return
                self.send_response(401)
                self.send_header("Content-Length", "0")
                self.end_headers()

        srv = ThreadingHTTPServer(("127.0.0.1", 0), LegacyMockHandler)
        thread = threading.Thread(target=srv.serve_forever, daemon=True)
        thread.start()
        try:
            with tempfile.TemporaryDirectory() as tmp:
                tmp_path = Path(tmp)
                tokens_file = tmp_path / "tokens.json"
                summary_file = tmp_path / "summary.json"
                tokens_file.write_text(json.dumps(["tok.secret.1", "tok.secret.2"]))
                port = srv.server_address[1]
                env = dict(
                    os.environ,
                    MASTER_URL=f"http://127.0.0.1:{port}/live/{session_id}/index.m3u8",
                    TOKENS_FILE=str(tokens_file),
                    VUS="2",
                    WARMUP_MS="500",
                    STEADY_MS="1600",
                    POST_KEEPALIVE_MS="200",
                    GRACEFUL_STOP_S="4",
                    POLL_INTERVAL_S="0.25",
                    SUMMARY_FILE=str(summary_file),
                    PHASE_URL=f"http://127.0.0.1:{port}/bench/start",
                )
                k6_script = Path(__file__).resolve().parent / "benchmark_hls_viewer.js"
                proc = subprocess.run(["k6", "run", "--quiet", str(k6_script)], env=env, capture_output=True, text=True, timeout=20)
                self.assertEqual(proc.returncode, 0, msg=proc.stderr or proc.stdout)
                summary = bench.summarize_k6_metrics(json.loads(summary_file.read_text()), "legacy", duration_s=1.6)
                self.assertTrue(summary["valid"], summary)
                self.assertEqual(summary["steady_errors"], 0)
                self.assertGreaterEqual(seg_downloads["video1_seg2.mp4"], 2)
                self.assertGreaterEqual(seg_downloads["video1_seg3.mp4"], 2)
                self.assertGreaterEqual(summary["bytes"]["steady_segment_payload_bytes"], 4 * len(seg_payload))
                self.assertNotIn("tok.secret.1", json.dumps(summary))
        finally:
            srv.shutdown()
            srv.server_close()
            thread.join()

    @unittest.skipUnless(shutil.which("k6"), "k6 binary is required for viewer script mock test")
    def test_k6_edge_mock_chunked_segments_window_cohorts_and_cache_statuses(self):
        session_id = "22222222-2222-4222-8222-222222222222"
        seg_payload = b"ftypmp42" * 10240  # 81,920 bytes chunked without Content-Length
        state_lock = threading.Lock()
        phase_ts = {"window_start_ms": None, "window_end_ms": None}
        pl_polls = {"count": 0}
        crossing_hits = {"count": 0}

        class EdgeMockHandler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *_args):
                pass

            def do_POST(self):
                length = int(self.headers.get("Content-Length", "0") or "0")
                raw = self.rfile.read(length) if length else b""
                if self.path == "/bench/start":
                    payload = json.loads(raw.decode())
                    with state_lock:
                        phase_ts["window_start_ms"] = payload["windowStartMs"]
                        phase_ts["window_end_ms"] = payload["windowEndMs"]
                    self.send_response(200)
                    self.send_header("Content-Length", "0")
                    self.end_headers()
                    return
                self.send_response(404)
                self.send_header("Content-Length", "0")
                self.end_headers()

            def do_GET(self):
                if self.path == f"/live/{session_id}/index.m3u8":
                    body = b"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2500000\nvideo1_stream.m3u8\n"
                    self.send_response(200)
                    self.send_header("Content-Length", str(len(body)))
                    self.send_header("X-Cache-Status", "HIT")
                    self.end_headers()
                    self.wfile.write(body)
                    return

                if self.path == f"/live/{session_id}/video1_stream.m3u8":
                    with state_lock:
                        pl_polls["count"] += 1
                        idx = pl_polls["count"]
                        w0 = phase_ts["window_start_ms"]
                    now = time.time() * 1000.0
                    segs = ["video1_seg0.mp4", "video1_seg1.mp4"]
                    if w0 is not None and now >= w0 + 100:
                        segs.append("video1_seg_stale.mp4")
                    if w0 is not None and now >= w0 + 500:
                        # Both VUs fetch this segment concurrently right before T1 and cross T1.
                        segs.append("video1_seg_crossing.mp4")
                    lines = ["#EXTM3U", "#EXT-X-TARGETDURATION:2", '#EXT-X-MAP:URI="video1_init.mp4"']
                    for s in segs:
                        lines.extend(["#EXTINF:2.0,", s])
                    body = ("\n".join(lines) + "\n").encode()
                    self.send_response(200)
                    self.send_header("Content-Length", str(len(body)))
                    self.send_header("X-Cache-Status", "STALE" if idx % 3 == 0 else "HIT")
                    self.end_headers()
                    self.wfile.write(body)
                    return

                if self.path == f"/live/{session_id}/video1_seg_crossing.mp4":
                    with state_lock:
                        crossing_hits["count"] += 1
                        hit_num = crossing_hits["count"]
                    time.sleep(1.3)  # both start inside [T0, T1) and finish well past T1!
                    if hit_num % 2 == 1:
                        self.send_response(200)
                        self.send_header("Transfer-Encoding", "chunked")
                        self.send_header("X-Cache-Status", "MISS")
                        self.end_headers()
                        self.wfile.write(f"{len(seg_payload):x}\r\n".encode() + seg_payload + b"\r\n0\r\n\r\n")
                    else:
                        self.send_response(503)
                        self.send_header("Content-Length", "0")
                        self.send_header("X-Cache-Status", "EXPIRED")
                        self.end_headers()
                    return

                if self.path.endswith(".mp4"):
                    cache_hdr = "UPDATING" if "stale" in self.path else "HIT"
                    self.send_response(200)
                    self.send_header("Transfer-Encoding", "chunked")
                    self.send_header("X-Cache-Status", cache_hdr)
                    self.end_headers()
                    self.wfile.write(f"{len(seg_payload):x}\r\n".encode() + seg_payload + b"\r\n0\r\n\r\n")
                    return

                self.send_response(404)
                self.send_header("Content-Length", "0")
                self.end_headers()

        srv = ThreadingHTTPServer(("127.0.0.1", 0), EdgeMockHandler)
        thread = threading.Thread(target=srv.serve_forever, daemon=True)
        thread.start()
        try:
            with tempfile.TemporaryDirectory() as tmp:
                tmp_path = Path(tmp)
                tokens_file = tmp_path / "tokens.json"
                summary_file = tmp_path / "summary.json"
                tokens_file.write_text(json.dumps(["edge.jwt.1", "edge.jwt.2"]))
                port = srv.server_address[1]
                env = dict(
                    os.environ,
                    MASTER_URL=f"http://127.0.0.1:{port}/live/{session_id}/index.m3u8",
                    TOKENS_FILE=str(tokens_file),
                    VUS="2",
                    WARMUP_MS="500",
                    STEADY_MS="900",
                    POST_KEEPALIVE_MS="200",
                    GRACEFUL_STOP_S="4",
                    POLL_INTERVAL_S="0.2",
                    SUMMARY_FILE=str(summary_file),
                    PHASE_URL=f"http://127.0.0.1:{port}/bench/start",
                )
                k6_script = Path(__file__).resolve().parent / "benchmark_hls_viewer.js"
                proc = subprocess.run(["k6", "run", "--quiet", str(k6_script)], env=env, capture_output=True, text=True, timeout=20)
                self.assertEqual(proc.returncode, 0, msg=proc.stderr or proc.stdout)
                summary = bench.summarize_k6_metrics(json.loads(summary_file.read_text()), "edge", duration_s=0.9)
                # Slow 200 (>1300ms) and slow 503 (error + EXPIRED) crossing T1 must both be counted!
                self.assertGreaterEqual(summary["steady_seg_errors"], 1, summary)
                self.assertGreaterEqual(summary["segment_ms"]["max"], 1200.0, summary)
                self.assertGreaterEqual(summary["cache"]["segment"]["miss_or_expired"], 2, summary)
                self.assertGreaterEqual(summary["cache"]["segment"]["stale_or_updating"], 2, summary)
                self.assertGreaterEqual(summary["bytes"]["steady_segment_payload_bytes"], 3 * len(seg_payload))
        finally:
            srv.shutdown()
            srv.server_close()
            thread.join()

    @unittest.skipUnless(shutil.which("k6"), "k6 binary is required for boundary cohort mock test")
    def test_k6_excludes_pre_t0_and_post_t1_requests_from_steady_cohort(self):
        session_id = "33333333-3333-4333-8333-333333333333"
        seg_payload = b"x" * 16384

        class BoundaryHandler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *_args):
                pass

            def do_POST(self):
                length = int(self.headers.get("Content-Length", "0") or "0")
                if length:
                    self.rfile.read(length)
                self.send_response(200)
                self.send_header("Content-Length", "0")
                self.end_headers()

            def do_GET(self):
                if self.path.endswith("index.m3u8"):
                    # Sleeps across T0 during warm-up join, finishes INSIDE [T0, T1) -> MUST BE EXCLUDED!
                    time.sleep(0.6)
                    body = b"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000000\nvideo1_stream.m3u8\n"
                    self.send_response(200)
                    self.send_header("Content-Length", str(len(body)))
                    self.send_header("X-Cache-Status", "HIT")
                    self.end_headers()
                    self.wfile.write(body)
                    return
                if self.path.endswith("video1_stream.m3u8"):
                    body = b"#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:2.0,\nseg0.mp4\n"
                    self.send_response(200)
                    self.send_header("Content-Length", str(len(body)))
                    self.send_header("X-Cache-Status", "HIT")
                    self.end_headers()
                    self.wfile.write(body)
                    return
                self.send_response(200)
                self.send_header("Content-Length", str(len(seg_payload)))
                self.send_header("X-Cache-Status", "HIT")
                self.end_headers()
                self.wfile.write(seg_payload)

        srv = ThreadingHTTPServer(("127.0.0.1", 0), BoundaryHandler)
        thread = threading.Thread(target=srv.serve_forever, daemon=True)
        thread.start()
        try:
            with tempfile.TemporaryDirectory() as tmp:
                tmp_path = Path(tmp)
                tokens_file = tmp_path / "tokens.json"
                summary_file = tmp_path / "summary.json"
                tokens_file.write_text(json.dumps(["boundary.jwt"]))
                port = srv.server_address[1]
                # Pre-T0 index.m3u8 starts at ~100ms, sleeps 600ms across T0=300ms and completes at ~700ms;
                # T1=500ms -> window [300, 500) ends BEFORE pre-T0 master finishes, and post-T1 video1_stream
                # starts at ~700ms (>= T1) -> ZERO steady requests!
                env = dict(
                    os.environ,
                    MASTER_URL=f"http://127.0.0.1:{port}/live/{session_id}/index.m3u8",
                    TOKENS_FILE=str(tokens_file),
                    VUS="1",
                    WARMUP_MS="300",
                    STEADY_MS="200",
                    POST_KEEPALIVE_MS="600",
                    GRACEFUL_STOP_S="3",
                    POLL_INTERVAL_S="0.0",
                    SUMMARY_FILE=str(summary_file),
                    PHASE_URL=f"http://127.0.0.1:{port}/bench/start",
                )
                k6_script = Path(__file__).resolve().parent / "benchmark_hls_viewer.js"
                proc = subprocess.run(["k6", "run", "--quiet", str(k6_script)], env=env, capture_output=True, text=True, timeout=20)
                self.assertEqual(proc.returncode, 0, msg=proc.stderr or proc.stdout)
                summary = bench.summarize_k6_metrics(json.loads(summary_file.read_text()), "edge", duration_s=0.2)
                self.assertIn("zero_steady_requests", summary["invalid_reasons"])
                self.assertIsNone(summary["steady_reqs"])
        finally:
            srv.shutdown()
            srv.server_close()
            thread.join()

    @staticmethod
    def _healthy_rate_run(mode: str, vus: int, tx_bytes: int, measured_s: float, *, est_fetches: int = 100, cpu_pct: float = 10.0) -> dict:
        tx_mbps = round((tx_bytes * 8.0) / (measured_s * 1_000_000.0), 3)
        tx_mib = round(tx_bytes / (1024 * 1024), 3)
        origin_stats = {
            "valid": True,
            "reasons": [],
            "measured_s": measured_s,
            "tx_bytes": tx_bytes,
            "tx_mib": tx_mib,
            "tx_mbps": tx_mbps,
            "rx_bytes": 1000,
            "rx_mbps": 0.001,
            "avg_cpu_pct": cpu_pct,
            "peak_mem_mib": 64.0,
            "tcp_8888_estab_max": 10,
        }
        edge_stats = (
            {
                "valid": True,
                "reasons": [],
                "measured_s": measured_s,
                "tx_bytes": 50_000_000,
                "tx_mib": 47.684,
                "tx_mbps": round((50_000_000 * 8.0) / (measured_s * 1_000_000.0), 3),
                "rx_bytes": tx_bytes,
                "rx_mbps": tx_mbps,
                "avg_cpu_pct": 12.0,
                "peak_mem_mib": 48.0,
                "tcp_8888_estab_max": vus,
            }
            if mode == "edge"
            else None
        )
        return {
            "mode": mode,
            "vus": vus,
            "validity": {"valid": True, "reasons": [], "warnings": []},
            "origin": origin_stats,
            "edge": edge_stats,
            "k6": {
                "steady_reqs": 500,
                "error_rate_pct": 0.0,
                "bytes": {
                    "steady_client_payload_mib": 47.684,
                    "steady_client_payload_mbps": 6.358,
                },
                "segment_ms": {"avg": 2.0, "p50": 2.0, "p95": 4.0, "p99": 5.0, "max": 6.0},
                "cache": {
                    "overall": {
                        "est_origin_fetches": est_fetches,
                        "header_coverage_pct": 99.0 if mode == "edge" else None,
                    },
                    "segment": {
                        "strict_hit_pct": 95.0 if mode == "edge" else None,
                        "cache_served_pct": 98.0 if mode == "edge" else None,
                    },
                },
            },
            "mediamtx": {
                "viewer_sessions_max": vus if mode == "legacy" else 0,
                "probe_sessions_max": 0,
                "cdn_sessions_max": 1 if mode == "edge" else 0,
            },
        }

    def test_build_comparison_rows_uses_byte_rate_and_blocks_invalid_intervals(self):
        # 60 MB / 60s vs 61 MB / 61s have identical 1 MB/s (8 Mbps) rate -> 0% reduction, 1x factor.
        same_rate = bench.build_comparison_rows([
            self._healthy_rate_run("legacy", 50, 60_000_000, 60.0),
            self._healthy_rate_run("edge", 50, 61_000_000, 61.0),
        ])
        self.assertEqual(len(same_rate), 1)
        self.assertTrue(same_rate[0]["comparison_valid"], same_rate[0])
        self.assertEqual(same_rate[0]["origin_egress_reduction_pct"], 0.0)
        self.assertEqual(same_rate[0]["origin_egress_factor"], 1.0)

        # 10 Mbps (75 MB / 60s) vs 2 Mbps (10 MB / 40s, asymmetric window) -> 80% reduction, 5x factor.
        five_x = bench.build_comparison_rows([
            self._healthy_rate_run("legacy", 200, 75_000_000, 60.0),
            self._healthy_rate_run("edge", 200, 10_000_000, 40.0),
        ])
        self.assertTrue(five_x[0]["comparison_valid"], five_x[0])
        self.assertEqual(five_x[0]["origin_egress_reduction_pct"], 80.0)
        self.assertEqual(five_x[0]["origin_egress_factor"], 5.0)

        # Missing, <=0, non-finite, or bool measured_s MUST force INVALID comparison and suppress savings.
        for bad_interval in (None, 0, 0.0, -5.0, float("nan"), float("inf"), float("-inf"), True, "60"):
            legacy_run = self._healthy_rate_run("legacy", 50, 75_000_000, 60.0)
            edge_run = self._healthy_rate_run("edge", 50, 15_000_000, 60.0)
            edge_run["origin"]["measured_s"] = bad_interval
            rows = bench.build_comparison_rows([legacy_run, edge_run])
            self.assertFalse(rows[0]["comparison_valid"], f"Expected invalid for measured_s={bad_interval!r}")
            self.assertIn("edge:invalid_measured_interval", rows[0]["invalid_reasons"])
            self.assertIsNone(rows[0]["origin_egress_reduction_pct"])
            self.assertIsNone(rows[0]["origin_egress_factor"])
            self.assertIsNone(rows[0]["origin_fetch_reduction_pct_est"])
            self.assertIsNone(rows[0]["edge_total_cpu_pct"])

    @staticmethod
    def _valid_edge_metrics() -> dict:
        return {
            "metrics": {
                "steady_reqs": {"values": {"count": 100}},
                "steady_playlist_reqs": {"values": {"count": 60}},
                "steady_segment_reqs": {"values": {"count": 40}},
                "steady_errors": {"values": {"count": 0}},
                "steady_active_vus": {"values": {"count": 10}},
                "steady_client_payload_bytes": {"values": {"count": 10_000_000}},
                "steady_segment_payload_bytes": {"values": {"count": 9_900_000}},
                "steady_playlist_ms": {"values": {"avg": 1.0, "med": 1.0, "p(95)": 2.0, "p(99)": 3.0, "max": 4.0}},
                "steady_segment_ms": {"values": {"avg": 2.0, "med": 2.0, "p(95)": 4.0, "p(99)": 5.0, "max": 6.0}},
                "steady_cache_hit": {"values": {"count": 96}},
                "steady_cache_miss_or_expired": {"values": {"count": 4}},
                "steady_seg_cache_hit": {"values": {"count": 38}},
                "steady_seg_cache_miss_or_expired": {"values": {"count": 2}},
                "bench_setup_done_ms": {"values": {"value": 1000.0}},
                "bench_scenario_start_ms": {"values": {"value": 1500.0}},
                "bench_window_start_ms": {"values": {"value": 6000.0}},
                "bench_window_end_ms": {"values": {"value": 21000.0}},
                "bench_teardown_ms": {"values": {"value": 22500.0}},
            }
        }

    def test_summarize_k6_metrics_rejects_malformed_counts_trends_clocks_and_distinguishes_zero(self):
        # Missing optional counters + explicit valid zero errors -> valid with 0.0% errors.
        healthy = bench.summarize_k6_metrics(self._valid_edge_metrics(), "edge", duration_s=15.0)
        self.assertTrue(healthy["valid"], healthy)
        self.assertEqual(healthy["steady_errors"], 0)
        self.assertEqual(healthy["error_rate_pct"], 0.0)
        self.assertEqual(healthy["steady_pl_errors"], 0)
        self.assertEqual(healthy["bytes"]["steady_payload_byte_gaps"], 0)

        # Missing required steady_errors must still fail distinctly from valid 0.
        missing_errors = self._valid_edge_metrics()
        del missing_errors["metrics"]["steady_errors"]
        res_missing_err = bench.summarize_k6_metrics(missing_errors, "edge", duration_s=15.0)
        self.assertFalse(res_missing_err["valid"])
        self.assertIn("missing_steady_errors_metric", res_missing_err["invalid_reasons"])
        self.assertIsNone(res_missing_err["error_rate_pct"])

        # Wrong top-level schema must not crash.
        for bad_top in ("oops", ["bad"], {"metrics": "oops"}, {"metrics": None}):
            res_schema = bench.summarize_k6_metrics(bad_top, "edge", duration_s=15.0)
            self.assertFalse(res_schema["valid"])
            self.assertIn("invalid_k6_summary_schema", res_schema["invalid_reasons"])
            self.assertIsNone(res_schema["steady_reqs"])

        # Malformed counters ("oops", NaN, Inf, -1, 1.5, bool, None, wrong metric dict) across required & optional counters.
        bad_values = ("oops", float("nan"), float("inf"), float("-inf"), -1, 1.5, True, None)
        for bad_val in bad_values:
            # Required counter steady_reqs
            payload = self._valid_edge_metrics()
            payload["metrics"]["steady_reqs"] = {"values": {"count": bad_val}}
            res = bench.summarize_k6_metrics(payload, "edge", duration_s=15.0)
            self.assertFalse(res["valid"])
            self.assertIn("malformed_k6_metric:steady_reqs", res["invalid_reasons"])
            self.assertIsNone(res["steady_reqs"])

            # Required counter steady_errors
            payload = self._valid_edge_metrics()
            payload["metrics"]["steady_errors"] = {"values": {"count": bad_val}}
            res = bench.summarize_k6_metrics(payload, "edge", duration_s=15.0)
            self.assertFalse(res["valid"])
            self.assertIn("malformed_k6_metric:steady_errors", res["invalid_reasons"])
            self.assertIsNone(res["steady_errors"])
            self.assertIsNone(res["error_rate_pct"])

            # Optional counter present with bad value MUST invalidate (unlike absent optional metric)
            payload = self._valid_edge_metrics()
            payload["metrics"]["steady_pl_errors"] = {"values": {"count": bad_val}}
            res = bench.summarize_k6_metrics(payload, "edge", duration_s=15.0)
            self.assertFalse(res["valid"])
            self.assertIn("malformed_k6_metric:steady_pl_errors", res["invalid_reasons"])
            self.assertIsNone(res["steady_pl_errors"])

            # Segment cache optional counter present with bad value MUST keep hit% None
            payload = self._valid_edge_metrics()
            payload["metrics"]["steady_seg_cache_hit"] = {"values": {"count": bad_val}}
            res = bench.summarize_k6_metrics(payload, "edge", duration_s=15.0)
            self.assertFalse(res["valid"])
            self.assertIn("malformed_k6_metric:steady_seg_cache_hit", res["invalid_reasons"])
            self.assertIsNone(res["cache"]["segment"]["strict_hit_pct"])

        bad_float_values = ("oops", float("nan"), float("inf"), float("-inf"), -0.1, True, None)
        for bad_float in bad_float_values:
            # Trend metric malformed
            payload = self._valid_edge_metrics()
            payload["metrics"]["steady_segment_ms"]["values"]["p(95)"] = bad_float
            res = bench.summarize_k6_metrics(payload, "edge", duration_s=15.0)
            self.assertFalse(res["valid"])
            self.assertIn("malformed_k6_metric:steady_segment_ms", res["invalid_reasons"])
            self.assertIsNone(res["segment_ms"]["p95"])

            # Clock gauge malformed
            payload = self._valid_edge_metrics()
            payload["metrics"]["bench_teardown_ms"] = {"values": {"value": bad_float}}
            res = bench.summarize_k6_metrics(payload, "edge", duration_s=15.0)
            self.assertFalse(res["valid"])
            self.assertIn("malformed_k6_metric:bench_teardown_ms", res["invalid_reasons"])
            self.assertIsNone(res["clocks"]["teardown_epoch_ms"])

        # Missing trend field inside present trend object -> malformed
        missing_quantile = self._valid_edge_metrics()
        del missing_quantile["metrics"]["steady_playlist_ms"]["values"]["p(99)"]
        res_q = bench.summarize_k6_metrics(missing_quantile, "edge", duration_s=15.0)
        self.assertFalse(res_q["valid"])
        self.assertIn("malformed_k6_metric:steady_playlist_ms", res_q["invalid_reasons"])
        self.assertIsNone(res_q["playlist_ms"]["p99"])

        # Direct malformed clock into evaluate_window_alignment must sanitize NaN and fail cleanly.
        tel = bench.parse_container_telemetry("tx_bytes=10\nrx_bytes=10\ncpu_usec=10\nmem_bytes=10\ntcp_8888_estab=1\n")
        t0 = bench.make_timed_snapshot(tel, 10.0, 10.05, 10_000.0, 10_050.0)
        t1 = bench.make_timed_snapshot(tel, 25.0, 25.05, 25_000.0, 25_050.0)
        win, win_reasons = bench.evaluate_window_alignment(
            warmup_s=5,
            duration_s=15,
            window_start_epoch_ms=10_000.0,
            window_end_epoch_ms=25_000.0,
            k6_clocks={"setup_done_epoch_ms": float("nan"), "scenario_start_epoch_ms": "oops", "teardown_epoch_ms": 26_000.0},
            k6_exited_before_t1=False,
            origin_t0=t0,
            origin_t1=t1,
        )
        self.assertIn("malformed_k6_lifecycle_clocks", win_reasons)
        self.assertIsNone(win["k6"]["setup_done_epoch_ms"])
        self.assertIsNone(win["k6"]["scenario_start_epoch_ms"])

    def test_corrupt_and_nan_k6_summary_files_preserve_telemetry_and_block_ab_savings(self):
        tel0 = bench.parse_container_telemetry("tx_bytes=1000\nrx_bytes=100\ncpu_usec=100000\nmem_bytes=10485760\ntcp_8888_estab=50\n")
        tel1 = bench.parse_container_telemetry("tx_bytes=75001000\nrx_bytes=100100\ncpu_usec=6100000\nmem_bytes=20971520\ntcp_8888_estab=50\n")
        origin_t0 = bench.make_timed_snapshot(tel0, 10.0, 10.05, 10_000.0, 10_050.0)
        origin_t1 = bench.make_timed_snapshot(tel1, 70.0, 70.05, 70_000.0, 70_050.0)

        cases = [
            ("corrupt_json", "{broken json", "k6_summary_corrupt_json"),
            ("nan_constant", '{"metrics": {"steady_reqs": {"values": {"count": NaN}}}}', "k6_summary_non_finite_constant"),
            ("inf_constant", '{"metrics": {"steady_reqs": {"values": {"count": Infinity}}}}', "k6_summary_non_finite_constant"),
            ("wrong_schema", '["not-a-dict"]', "k6_summary_invalid_schema"),
            ("oops_count", json.dumps({"metrics": {"steady_reqs": {"values": {"count": "oops"}}}}), "malformed_k6_metric:steady_reqs"),
        ]

        valid_edge = self._healthy_rate_run("edge", 50, 15_000_000, 60.0)
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            for label, file_content, expected_reason in cases:
                summary_path = tmp_path / f"{label}.json"
                summary_path.write_text(file_content, encoding="utf-8")

                # Include simulated leaked token/secret in raw container logs to confirm scrubbing.
                leaked_logs = bench.scan_origin_logs_for_callbacks(
                    "http://127.0.0.1:8082/internal?token=eyJabc.def.ghi Bearer secret-jwt bench-cdn-deadbeef"
                )
                run = bench.assemble_run_result(
                    mode="legacy",
                    vus=50,
                    warmup_s=10,
                    duration_s=60,
                    window_start_epoch_ms=10_000.0,
                    window_end_epoch_ms=70_000.0,
                    k6_exited_before_t1=False,
                    origin_t0=origin_t0,
                    origin_t1=origin_t1,
                    origin_mem_samples=[10485760, 20971520],
                    origin_tcp_samples=[50],
                    edge_t0=None,
                    edge_t1=None,
                    edge_mem_samples=[],
                    edge_tcp_samples=[],
                    mediamtx_info={"viewer_sessions_avg": 50.0, "viewer_sessions_max": 50, "probe_sessions_max": 0, "cdn_sessions_max": 0},
                    ingest_info={"online_start": True, "online_end": True, "online_sampled_all": True, "bytes_delta": 5000000, "ffmpeg_alive": True},
                    hooks_cleared=True,
                    origin_callback_logs=leaked_logs,
                    legacy_probe_cleanup={"kicked": 1, "remaining_probe_sessions": 0},
                    summary_path=summary_path,
                )

                # Measured telemetry MUST stay intact even when k6 summary is broken.
                self.assertEqual(run["origin"]["tx_mbps"], 10.0)
                self.assertEqual(run["origin"]["avg_cpu_pct"], 10.0)
                self.assertEqual(run["mediamtx"]["viewer_sessions_max"], 50)
                self.assertFalse(run["validity"]["valid"])
                self.assertIn(expected_reason, run["validity"]["reasons"])

                comparisons = bench.build_comparison_rows([run, valid_edge])
                self.assertFalse(comparisons[0]["comparison_valid"])
                self.assertIsNone(comparisons[0]["origin_egress_reduction_pct"])
                self.assertIsNone(comparisons[0]["origin_egress_factor"])
                self.assertIsNone(comparisons[0]["origin_fetch_reduction_pct_est"])
                self.assertIsNone(comparisons[0]["edge_total_cpu_pct"])

                report = {
                    "meta": {
                        "generated_at": "2026-12-03T12:00:00Z",
                        "git_branch": "refactor/hls-edge-cdn",
                        "git_commit": "abc123",
                        "resolution": "1280x720",
                        "fps": 30,
                        "source_bitrate_mbps": 2.7,
                        "clip_seconds": 12,
                        "warmup_s": 10,
                        "duration_s": 60,
                        "poll_interval_s": 1.0,
                        "max_clock_drift_ms": 1500.0,
                        "origin_cpus": None,
                        "edge_cpus": None,
                    },
                    "runs": [run, valid_edge],
                    "comparisons": comparisons,
                }
                md = bench.render_markdown_report(report)
                self.assertIn("FAIL (", md)
                self.assertIn("INVALID (", md)
                self.assertIn("10.0 Mbps", md)
                self.assertIn("N/A", md)

                raw_json = bench.serialize_report_json(report)
                self.assertNotIn("eyJabc", raw_json)
                self.assertNotIn("secret-jwt", raw_json)
                self.assertNotIn("bench-cdn-deadbeef", raw_json)
                reparsed = json.loads(raw_json, parse_constant=bench._reject_json_constant)
                self.assertEqual(len(reparsed["runs"]), 2)


if __name__ == "__main__":
    unittest.main()
