#!/usr/bin/env python3
"""Isolated A/B benchmark suite: legacy direct MediaMTX vs OpenResty media-edge CDN.

Runs Scenario 1 (Steady-State Concurrency + Origin Footprint) completely isolated
from Java services, databases, Redis, Kafka, and Vite using a pre-generated CBR
FFmpeg clip, k6 viewer simulation, mock JWKS server, and container cgroup/net
telemetry. Never prints or writes raw JWTs or CDN secrets.
"""

from __future__ import annotations

from concurrent.futures import ThreadPoolExecutor
import argparse
from datetime import datetime, timezone
import http.client
import http.cookiejar
import http.server
import json
import math
import os
from pathlib import Path
import re
import shutil
import statistics
import subprocess
import sys
import tempfile
import threading
import time
from urllib.error import HTTPError, URLError
from urllib.parse import quote, urljoin
from urllib.request import HTTPCookieProcessor, ProxyHandler, Request, build_opener
from uuid import uuid4

SCRIPT_DIR = Path(__file__).resolve().parent
REPO_ROOT = SCRIPT_DIR.parents[2]
sys.path.insert(0, str(SCRIPT_DIR))
import fixture  # noqa: E402

ORIGIN_PORT_RTMP = 19935
ORIGIN_PORT_CONTROL = 19997
PLAYBACK_PORT = 19898
SAMPLE_INTERVAL_S = 2.0
EDGE_IMAGE_TAG = "reallive-media-edge:bench"
SERVER_IMAGE_PRIMARY = "reallive-media-server:1.21.2"
SERVER_IMAGE_FALLBACK = "reallive-mediamtx:1.21.2"
DEFAULT_ALLOWED_ORIGIN = "http://localhost:5173"

PROBE_SUBJECT = "00000000-0000-4000-8000-000000000999"
HOOK_FIELDS = ("runOnOnline", "runOnOffline", "runOnRead", "runOnUnread")
REQUIRED_TELEMETRY_KEYS = ("tx_bytes", "rx_bytes", "cpu_usec", "mem_bytes", "tcp_8888_estab")

DEFAULT_MAX_CLOCK_DRIFT_MS = 1500.0
DEFAULT_MAX_SNAPSHOT_DURATION_MS = 2000.0
CACHE_COVERAGE_MIN_PCT = 95.0

CONTAINER_TELEMETRY_CMD = r"""
NET_DIR=${BENCH_NET_DIR:-/sys/class/net}
CGROUP_V2_CPU=${BENCH_CGROUP_V2_CPU:-/sys/fs/cgroup/cpu.stat}
CGROUP_V2_MEM=${BENCH_CGROUP_V2_MEM:-/sys/fs/cgroup/memory.current}
CGROUP_V1_CPU=${BENCH_CGROUP_V1_CPU:-/sys/fs/cgroup/cpuacct/cpuacct.usage}
CGROUP_V1_MEM=${BENCH_CGROUP_V1_MEM:-/sys/fs/cgroup/memory/memory.usage_in_bytes}
PROC_TCP=${BENCH_PROC_TCP:-/proc/net/tcp}
PROC_TCP6=${BENCH_PROC_TCP6:-/proc/net/tcp6}

iface=eth0
if [ ! -r "$NET_DIR/$iface/statistics/tx_bytes" ] && [ -d "$NET_DIR" ]; then
  iface=$(ls "$NET_DIR" | grep -v '^lo$' | head -n 1)
fi
if [ -n "$iface" ] && [ -r "$NET_DIR/$iface/statistics/tx_bytes" ]; then
  printf 'tx_bytes=%s\n' "$(cat "$NET_DIR/$iface/statistics/tx_bytes")"
fi
if [ -n "$iface" ] && [ -r "$NET_DIR/$iface/statistics/rx_bytes" ]; then
  printf 'rx_bytes=%s\n' "$(cat "$NET_DIR/$iface/statistics/rx_bytes")"
fi
if [ -r "$CGROUP_V2_CPU" ]; then
  awk '/^usage_usec / {printf "cpu_usec=%s\n", $2; found=1} END {if (!found) exit 0}' "$CGROUP_V2_CPU"
elif [ -r "$CGROUP_V1_CPU" ]; then
  cpu_ns=$(cat "$CGROUP_V1_CPU")
  if [ -n "$cpu_ns" ]; then
    awk -v ns="$cpu_ns" 'BEGIN {printf "cpu_usec=%.0f\n", ns / 1000}'
  fi
fi
if [ -r "$CGROUP_V2_MEM" ]; then
  printf 'mem_bytes=%s\n' "$(cat "$CGROUP_V2_MEM")"
elif [ -r "$CGROUP_V1_MEM" ]; then
  printf 'mem_bytes=%s\n' "$(cat "$CGROUP_V1_MEM")"
fi
tcp_files=""
[ -r "$PROC_TCP" ] && tcp_files="$PROC_TCP"
[ -r "$PROC_TCP6" ] && tcp_files="$tcp_files $PROC_TCP6"
if [ -n "$tcp_files" ]; then
  awk '$2 ~ /:22B8$/ && $4 == "01" {c++} END {printf "tcp_8888_estab=%d\n", c+0}' $tcp_files
fi
""".strip()


def parse_vu_list(value: str) -> list[int]:
    """Parse a comma-separated list of positive VU counts, preserving order."""
    parsed: list[int] = []
    seen: set[int] = set()
    for token in value.split(","):
        stripped = token.strip()
        if not stripped:
            continue
        vu = int(stripped)
        if vu <= 0:
            raise ValueError(f"VU count must be positive, got {vu}")
        if vu not in seen:
            seen.add(vu)
            parsed.append(vu)
    if not parsed:
        raise ValueError("At least one VU count is required")
    return parsed


def strip_edge_mediamtx_options(yaml_text: str) -> str:
    """Strip Edge-only directives from mediamtx.yml as a legacy fallback."""
    kept: list[str] = []
    for line in yaml_text.splitlines():
        if re.match(r"^\s*(hlsAlwaysRemux|hlsCDNSecret)\s*:", line):
            continue
        kept.append(line)
    return "\n".join(kept) + ("\n" if yaml_text.endswith("\n") else "")


def resolve_legacy_mediamtx_config(repo_root: Path) -> tuple[str, str]:
    """Load mediamtx.yml for the legacy direct-origin run."""
    for ref in ("legacy/hls-direct-origin", "main"):
        proc = subprocess.run(
            ["git", "-C", str(repo_root), "show", f"{ref}:media-server/config/mediamtx.yml"],
            capture_output=True,
            text=True,
        )
        if proc.returncode == 0 and proc.stdout.strip():
            return proc.stdout, f"git:{ref}"
    current = (repo_root / "media-server/config/mediamtx.yml").read_text()
    return strip_edge_mediamtx_options(current), "stripped-current"


def build_ingest_path_payload() -> dict:
    """Provision ingest path with all four lifecycle/viewer hooks explicitly cleared."""
    return {
        "source": "publisher",
        "overridePublisher": False,
        "runOnOnline": "",
        "runOnOffline": "",
        "runOnRead": "",
        "runOnUnread": "",
    }


def build_playback_path_payload(ingest_path: str, relay_jwt: str) -> dict:
    """Provision playback path pulling internal RTMP relay with all four hooks cleared."""
    return {
        "source": f"rtmp://127.0.0.1:1935/{ingest_path}?token={relay_jwt}",
        "sourceOnDemand": False,
        "runOnOnline": "",
        "runOnOffline": "",
        "runOnRead": "",
        "runOnUnread": "",
    }


def verify_path_hooks_cleared(path_name: str, fetch_json=http_json if "http_json" in globals() else None) -> dict[str, str]:
    """Verify MediaMTX effective path config has empty values for all four hook fields."""
    if fetch_json is None:
        fetch_json = http_json
    st, cfg = fetch_json(f"http://127.0.0.1:{ORIGIN_PORT_CONTROL}/v3/config/paths/get/{quote(path_name, safe='/')}")
    if st != 200 or not isinstance(cfg, dict):
        raise RuntimeError(f"Unable to read effective path config for {path_name}: status={st}")
    non_empty = {field: cfg.get(field) for field in HOOK_FIELDS if cfg.get(field) != ""}
    if non_empty:
        raise RuntimeError(f"Inherited non-empty hooks detected on {path_name}: {list(non_empty.keys())}")
    return {field: "" for field in HOOK_FIELDS}


def provision_benchmark_paths(ingest_path: str, live_path: str, relay_jwt: str, fetch_json=None) -> dict[str, bool]:
    """Provision ingest and live paths and verify zero inherited hooks on MediaMTX."""
    if fetch_json is None:
        fetch_json = http_json
    st_in, _ = fetch_json(
        f"http://127.0.0.1:{ORIGIN_PORT_CONTROL}/v3/config/paths/add/{quote(ingest_path, safe='/')}",
        method="POST",
        payload=build_ingest_path_payload(),
    )
    if st_in != 200:
        raise RuntimeError(f"Failed to provision ingest path: {st_in}")

    st_live, _ = fetch_json(
        f"http://127.0.0.1:{ORIGIN_PORT_CONTROL}/v3/config/paths/add/{quote(live_path, safe='/')}",
        method="POST",
        payload=build_playback_path_payload(ingest_path, relay_jwt),
    )
    if st_live != 200:
        raise RuntimeError(f"Failed to provision live playback path: {st_live}")

    verify_path_hooks_cleared(ingest_path, fetch_json=fetch_json)
    verify_path_hooks_cleared(live_path, fetch_json=fetch_json)
    return {"ingest_hooks_cleared": True, "live_hooks_cleared": True}


def _redact_secrets(text: str) -> str:
    """Scrub tokens, query parameters, and benchmark CDN secrets before logging or persistence."""
    redacted = re.sub(r"\?[^\s'\"]+", "?<redacted>", text)
    redacted = re.sub(r"(?i)\bBearer\s+[A-Za-z0-9._~+/=-]+", "Bearer <redacted>", redacted)
    redacted = re.sub(r"\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\b", "<jwt-redacted>", redacted)
    redacted = re.sub(r"\bbench-cdn-[0-9a-f]+\b", "<secret-redacted>", redacted)
    return redacted


def scan_origin_logs_for_callbacks(logs_text: str) -> list[str]:
    """Detect any unintended backend hook executions or :8082 callback attempts in MediaMTX logs."""
    patterns = (
        "Media callback unavailable",
        "Media callback rejected",
        "Media hook failed",
        "Viewer callback",
        "Viewer hook failed",
        ":8082",
    )
    findings: list[str] = []
    for line in logs_text.splitlines():
        if any(pat in line for pat in patterns):
            findings.append(_redact_secrets(line.strip())[:200])
    return findings


def parse_container_telemetry(raw_text: str) -> dict:
    """Parse key=value lines strictly; flag missing or invalid required telemetry keys."""
    values: dict[str, int] = {}
    invalid_keys: list[str] = []
    for line in raw_text.splitlines():
        line = line.strip()
        if "=" not in line:
            continue
        key, val = line.split("=", 1)
        if key in REQUIRED_TELEMETRY_KEYS:
            try:
                parsed_val = int(val.strip())
                if parsed_val < 0:
                    invalid_keys.append(key)
                else:
                    values[key] = parsed_val
            except ValueError:
                invalid_keys.append(key)

    missing_keys = [k for k in REQUIRED_TELEMETRY_KEYS if k not in values]
    return {
        "values": values,
        "missing_keys": missing_keys,
        "invalid_keys": sorted(set(invalid_keys)),
        "valid": len(missing_keys) == 0 and len(invalid_keys) == 0,
    }


def make_timed_snapshot(
    parsed_telemetry: dict,
    mono_before: float,
    mono_after: float,
    epoch_ms_before: float,
    epoch_ms_after: float,
) -> dict:
    """Attach exact monotonic and epoch timestamps to a parsed container telemetry snapshot."""
    return {
        "telemetry": parsed_telemetry,
        "mono_before": mono_before,
        "mono_after": mono_after,
        "mono_mid": (mono_before + mono_after) / 2.0,
        "epoch_ms_before": epoch_ms_before,
        "epoch_ms_after": epoch_ms_after,
        "epoch_ms_mid": (epoch_ms_before + epoch_ms_after) / 2.0,
        "snap_duration_ms": round(max(0.0, (mono_after - mono_before) * 1000.0), 2),
    }


def compute_interval_stats(
    snap_t0: dict,
    snap_t1: dict,
    mem_samples: list[int] | None = None,
    tcp_samples: list[int] | None = None,
) -> dict:
    """Compute container stats normalized strictly by that container's own measured interval."""
    tel0 = snap_t0["telemetry"]
    tel1 = snap_t1["telemetry"]
    elapsed_s = snap_t1["mono_mid"] - snap_t0["mono_mid"]
    reasons: list[str] = []

    if not tel0["valid"]:
        reasons.append(f"t0_incomplete_telemetry:{','.join(tel0['missing_keys'] + tel0['invalid_keys'])}")
    if not tel1["valid"]:
        reasons.append(f"t1_incomplete_telemetry:{','.join(tel1['missing_keys'] + tel1['invalid_keys'])}")
    if not (math.isfinite(elapsed_s) and elapsed_s > 0.0):
        reasons.append("non_positive_elapsed")

    v0 = tel0["values"]
    v1 = tel1["values"]

    all_mem = [m for m in (list(mem_samples or []) + [v0.get("mem_bytes"), v1.get("mem_bytes")]) if isinstance(m, int)]
    all_tcp = [t for t in (list(tcp_samples or []) + [v0.get("tcp_8888_estab"), v1.get("tcp_8888_estab")]) if isinstance(t, int)]
    peak_mem_mib = round(max(all_mem) / (1024 * 1024), 2) if all_mem else None
    tcp_max = max(all_tcp) if all_tcp else None

    if not reasons:
        for counter_key in ("tx_bytes", "rx_bytes", "cpu_usec"):
            if v1[counter_key] < v0[counter_key]:
                reasons.append(f"counter_regression:{counter_key}")

    if reasons:
        return {
            "valid": False,
            "reasons": reasons,
            "measured_s": round(elapsed_s, 3) if math.isfinite(elapsed_s) and elapsed_s > 0 else None,
            "tx_bytes": None,
            "tx_mib": None,
            "tx_mbps": None,
            "rx_bytes": None,
            "rx_mbps": None,
            "avg_cpu_pct": None,
            "peak_mem_mib": peak_mem_mib,
            "tcp_8888_estab_max": tcp_max,
        }

    tx_bytes = v1["tx_bytes"] - v0["tx_bytes"]
    rx_bytes = v1["rx_bytes"] - v0["rx_bytes"]
    cpu_usec = v1["cpu_usec"] - v0["cpu_usec"]

    return {
        "valid": True,
        "reasons": [],
        "measured_s": round(elapsed_s, 3),
        "tx_bytes": tx_bytes,
        "tx_mib": round(tx_bytes / (1024 * 1024), 3),
        "tx_mbps": round((tx_bytes * 8) / (elapsed_s * 1_000_000), 3),
        "rx_bytes": rx_bytes,
        "rx_mbps": round((rx_bytes * 8) / (elapsed_s * 1_000_000), 3),
        "avg_cpu_pct": round((cpu_usec / (elapsed_s * 1_000_000)) * 100.0, 2),
        "peak_mem_mib": peak_mem_mib,
        "tcp_8888_estab_max": tcp_max,
    }


def _is_finite_number(val: object) -> bool:
    """Return True only for non-bool finite int/float numbers."""
    return isinstance(val, (int, float)) and not isinstance(val, bool) and math.isfinite(float(val))


def _finite_or_none(val: object) -> float | None:
    return float(val) if _is_finite_number(val) else None


def _parse_non_neg_finite(val: object) -> float | None:
    if not _is_finite_number(val):
        return None
    num = float(val)
    return num if num >= 0.0 else None


def _parse_positive_finite(val: object) -> float | None:
    if not _is_finite_number(val):
        return None
    num = float(val)
    return num if num > 0.0 else None


def _reject_json_constant(token: str) -> None:
    raise ValueError(f"Non-finite JSON constant: {token}")


def load_k6_summary(summary_path: Path) -> tuple[dict, str | None]:
    """Read k6 summary JSON strictly; never crash on missing, corrupt, non-finite, or wrong-type files."""
    if not summary_path.is_file():
        return {}, "k6_summary_missing"
    try:
        raw_text = summary_path.read_text(encoding="utf-8")
    except (OSError, UnicodeDecodeError):
        return {}, "k6_summary_unreadable"

    try:
        parsed = json.loads(raw_text, parse_constant=_reject_json_constant)
    except json.JSONDecodeError:
        return {}, "k6_summary_corrupt_json"
    except ValueError:
        return {}, "k6_summary_non_finite_constant"

    if not isinstance(parsed, dict):
        return {}, "k6_summary_invalid_schema"
    return parsed, None


def serialize_report_json(report: dict) -> str:
    """Serialize report dictionary as strict JSON with NaN/Infinity disallowed."""
    return json.dumps(report, indent=2, allow_nan=False) + "\n"


def _metric_entry(metrics: dict, name: str) -> dict | None:
    entry = metrics.get(name)
    if not isinstance(entry, dict):
        return None
    values = entry.get("values")
    return values if isinstance(values, dict) else None


def _parse_count_metric(metrics: dict, name: str) -> tuple[int | None, str]:
    """Parse a non-negative integer counter, separating absent metrics from malformed entries."""
    if name not in metrics:
        return None, "missing"
    values = _metric_entry(metrics, name)
    if values is None or "count" not in values:
        return None, "malformed"
    raw = values["count"]
    if not _is_finite_number(raw):
        return None, "malformed"
    num = float(raw)
    if num < 0.0 or not num.is_integer():
        return None, "malformed"
    return (raw if isinstance(raw, int) else int(num)), "ok"


def _parse_value_metric(metrics: dict, name: str) -> tuple[float | None, str]:
    """Parse a non-negative finite gauge metric, separating absent metrics from malformed entries."""
    if name not in metrics:
        return None, "missing"
    values = _metric_entry(metrics, name)
    if values is None or "value" not in values:
        return None, "malformed"
    parsed = _parse_non_neg_finite(values["value"])
    if parsed is None:
        return None, "malformed"
    return parsed, "ok"


def _parse_trend_metric(metrics: dict, name: str) -> tuple[dict[str, float | None], str]:
    """Parse required latency trend quantiles strictly, rejecting non-finite or negative values."""
    empty = {"avg": None, "p50": None, "p95": None, "p99": None, "max": None}
    if name not in metrics:
        return empty, "missing"
    values = _metric_entry(metrics, name)
    if values is None:
        return empty, "malformed"
    required = ("avg", "med", "p(95)", "p(99)", "max")
    parsed: dict[str, float] = {}
    for key in required:
        num = _parse_non_neg_finite(values.get(key))
        if num is None:
            return empty, "malformed"
        parsed[key] = round(num, 2)
    if "min" in values and _parse_non_neg_finite(values["min"]) is None:
        return empty, "malformed"
    return {
        "avg": parsed["avg"],
        "p50": parsed["med"],
        "p95": parsed["p(95)"],
        "p99": parsed["p(99)"],
        "max": parsed["max"],
    }, "ok"


def _metric_count(metrics: dict, name: str) -> int | None:
    value, status = _parse_count_metric(metrics, name)
    return value if status == "ok" else None


def _metric_value(metrics: dict, name: str) -> float | None:
    value, status = _parse_value_metric(metrics, name)
    return value if status == "ok" else None


def _metric_trend(metrics: dict, name: str) -> dict[str, float | None]:
    trend, _ = _parse_trend_metric(metrics, name)
    return trend


def _summarize_cache_bucket(
    *,
    mode: str,
    total_reqs: int | None,
    network_failures: int | None,
    hit: int | None,
    stale_or_updating: int | None,
    miss_or_expired: int | None,
    bypass_or_revalidated: int | None,
    no_header: int | None,
    unknown_status: int | None,
    malformed: bool = False,
) -> dict:
    """Summarize cache metrics strictly without conflating HIT with STALE or masking unknowns."""
    result = {
        "total_reqs": total_reqs,
        "network_failures": network_failures,
        "hit": hit,
        "stale_or_updating": stale_or_updating,
        "miss_or_expired": miss_or_expired,
        "bypass_or_revalidated": bypass_or_revalidated,
        "no_header": no_header,
        "unknown_status": unknown_status,
        "cache_served_reqs": None,
        "header_coverage_pct": None,
        "strict_hit_pct": None,
        "stale_or_updating_pct": None,
        "cache_served_pct": None,
        "miss_or_expired_pct": None,
        "bypass_or_revalidated_pct": None,
        "est_origin_fetches": None,
        "est_origin_fetch_pct": None,
        "est_origin_offload_pct": None,
    }

    counts = (
        total_reqs,
        network_failures,
        hit,
        stale_or_updating,
        miss_or_expired,
        bypass_or_revalidated,
        no_header,
        unknown_status,
    )
    if malformed or any(c is None for c in counts) or total_reqs is None or total_reqs <= 0:
        return result

    cache_served = hit + stale_or_updating
    origin_attempted_fetches = miss_or_expired + bypass_or_revalidated
    classified_known = cache_served + origin_attempted_fetches
    header_coverage_pct = round((classified_known / total_reqs) * 100.0, 2)
    result["cache_served_reqs"] = cache_served
    result["header_coverage_pct"] = header_coverage_pct

    if mode == "legacy":
        result["est_origin_fetches"] = total_reqs
        result["est_origin_fetch_pct"] = 100.0
        result["est_origin_offload_pct"] = 0.0
        return result

    if header_coverage_pct >= CACHE_COVERAGE_MIN_PCT:
        result["strict_hit_pct"] = round((hit / total_reqs) * 100.0, 2)
        result["stale_or_updating_pct"] = round((stale_or_updating / total_reqs) * 100.0, 2)
        result["cache_served_pct"] = round((cache_served / total_reqs) * 100.0, 2)
        result["miss_or_expired_pct"] = round((miss_or_expired / total_reqs) * 100.0, 2)
        result["bypass_or_revalidated_pct"] = round((bypass_or_revalidated / total_reqs) * 100.0, 2)
        result["est_origin_fetches"] = origin_attempted_fetches
        result["est_origin_fetch_pct"] = round((origin_attempted_fetches / total_reqs) * 100.0, 2)
        result["est_origin_offload_pct"] = round((cache_served / total_reqs) * 100.0, 2)

    return result


def summarize_k6_metrics(
    k6_summary: object,
    mode: str,
    duration_s: float | None = None,
    summary_error: str | None = None,
) -> dict:
    """Extract strict steady-state QoE, payload bytes, and cache classifications from k6 summary."""
    invalid_reasons: list[str] = []
    if summary_error:
        invalid_reasons.append(summary_error)

    if not isinstance(k6_summary, dict):
        if not summary_error:
            invalid_reasons.append("invalid_k6_summary_schema")
        metrics: dict = {}
    elif "metrics" not in k6_summary:
        if not summary_error:
            invalid_reasons.append("missing_k6_metrics")
        metrics = {}
    elif not isinstance(k6_summary["metrics"], dict):
        if not summary_error:
            invalid_reasons.append("invalid_k6_summary_schema")
        metrics = {}
    else:
        metrics = k6_summary["metrics"]

    def read_count(name: str, *, default_when_missing: int | None = 0) -> tuple[int | None, str]:
        val, status = _parse_count_metric(metrics, name)
        if status == "malformed":
            invalid_reasons.append(f"malformed_k6_metric:{name}")
            return None, status
        if status == "missing":
            return default_when_missing, status
        return val, status

    reqs, reqs_status = read_count("steady_reqs", default_when_missing=None)
    playlist_reqs, pl_reqs_status = read_count("steady_playlist_reqs", default_when_missing=0)
    segment_reqs, seg_reqs_status = read_count("steady_segment_reqs", default_when_missing=0)
    errors, errors_status = read_count("steady_errors", default_when_missing=None)
    pl_errors, pl_err_status = read_count("steady_pl_errors", default_when_missing=0)
    seg_errors, seg_err_status = read_count("steady_seg_errors", default_when_missing=0)
    net_errors, _ = read_count("steady_network_errors", default_when_missing=0)
    pl_net_errors, _ = read_count("steady_pl_network_errors", default_when_missing=0)
    seg_net_errors, _ = read_count("steady_seg_network_errors", default_when_missing=0)
    active_vus, active_vus_status = read_count("steady_active_vus", default_when_missing=0)

    if reqs_status != "malformed" and (reqs is None or reqs == 0):
        invalid_reasons.append("zero_steady_requests")

    error_rate_pct: float | None = None
    if reqs is not None and reqs > 0:
        if errors_status == "missing":
            invalid_reasons.append("missing_steady_errors_metric")
        elif errors_status == "ok" and errors is not None:
            if errors > reqs:
                invalid_reasons.append("steady_errors_exceed_requests")
            else:
                error_rate_pct = round((errors / reqs) * 100.0, 3)

    playlist_ms, pl_ms_status = _parse_trend_metric(metrics, "steady_playlist_ms")
    if pl_ms_status == "malformed":
        invalid_reasons.append("malformed_k6_metric:steady_playlist_ms")
    segment_ms, seg_ms_status = _parse_trend_metric(metrics, "steady_segment_ms")
    if seg_ms_status == "malformed":
        invalid_reasons.append("malformed_k6_metric:steady_segment_ms")

    pl_success_count = max(0, playlist_reqs - pl_errors) if playlist_reqs is not None and pl_errors is not None else None
    seg_success_count = max(0, segment_reqs - seg_errors) if segment_reqs is not None and seg_errors is not None else None

    if seg_reqs_status != "malformed" and seg_err_status != "malformed" and seg_ms_status != "malformed":
        if segment_reqs == 0 or seg_success_count == 0 or segment_ms["p95"] is None:
            invalid_reasons.append("zero_steady_segment_deliveries")
    if pl_reqs_status != "malformed" and pl_err_status != "malformed" and pl_ms_status == "missing":
        if pl_success_count is not None and pl_success_count > 0:
            invalid_reasons.append("missing_steady_playlist_ms")

    payload_bytes, payload_status = read_count("steady_client_payload_bytes", default_when_missing=None)
    seg_payload_bytes, seg_payload_status = read_count("steady_segment_payload_bytes", default_when_missing=None)
    byte_gaps, byte_gaps_status = read_count("steady_payload_byte_gaps", default_when_missing=0)
    full_run_wire_rx, _ = read_count("data_received", default_when_missing=None)

    byte_accounting_valid = True
    if byte_gaps_status == "malformed" or payload_status == "malformed" or seg_payload_status == "malformed":
        byte_accounting_valid = False
    elif byte_gaps is not None and byte_gaps > 0:
        byte_accounting_valid = False
        invalid_reasons.append("steady_payload_byte_gaps")
    elif seg_success_count is not None and seg_success_count > 0 and (seg_payload_bytes is None or seg_payload_bytes <= 0):
        byte_accounting_valid = False
        invalid_reasons.append("segment_payload_bytes_unavailable")
    elif reqs is not None and reqs > 0 and (errors is None or errors < reqs) and payload_bytes is None:
        byte_accounting_valid = False
        invalid_reasons.append("client_payload_bytes_missing")
    elif reqs is None or reqs == 0:
        byte_accounting_valid = False

    duration_val = _parse_positive_finite(duration_s)
    if byte_accounting_valid and payload_bytes is not None:
        payload_mib = round(payload_bytes / (1024 * 1024), 3)
        payload_mbps = round((payload_bytes * 8) / (duration_val * 1_000_000), 3) if duration_val is not None else None
    else:
        payload_bytes = None
        seg_payload_bytes = None
        payload_mib = None
        payload_mbps = None

    def read_cache_bucket(prefix: str, total: int | None, net_err: int | None, parent_malformed: bool) -> dict:
        bucket_vals: dict[str, int | None] = {}
        bucket_malformed = parent_malformed or total is None or net_err is None
        for suffix in (
            "hit",
            "stale_or_updating",
            "miss_or_expired",
            "bypass_or_revalidated",
            "no_header",
            "unknown",
        ):
            val, st = read_count(f"{prefix}_{suffix}", default_when_missing=0)
            if st == "malformed":
                bucket_malformed = True
            bucket_vals[suffix] = val
        return _summarize_cache_bucket(
            mode=mode,
            total_reqs=total,
            network_failures=net_err,
            hit=bucket_vals["hit"],
            stale_or_updating=bucket_vals["stale_or_updating"],
            miss_or_expired=bucket_vals["miss_or_expired"],
            bypass_or_revalidated=bucket_vals["bypass_or_revalidated"],
            no_header=bucket_vals["no_header"],
            unknown_status=bucket_vals["unknown"],
            malformed=bucket_malformed,
        )

    overall_cache = read_cache_bucket("steady_cache", reqs, net_errors, reqs_status == "malformed")
    playlist_cache = read_cache_bucket(
        "steady_pl_cache",
        playlist_reqs if reqs is not None else None,
        pl_net_errors if reqs is not None else None,
        pl_reqs_status == "malformed" or reqs_status == "malformed",
    )
    segment_cache = read_cache_bucket(
        "steady_seg_cache",
        segment_reqs if reqs is not None else None,
        seg_net_errors if reqs is not None else None,
        seg_reqs_status == "malformed" or reqs_status == "malformed",
    )

    if mode == "edge" and reqs is not None and reqs > 0 and not any(r.startswith("malformed_k6_metric:steady_cache") for r in invalid_reasons):
        cov = overall_cache["header_coverage_pct"]
        if cov is None or cov < CACHE_COVERAGE_MIN_PCT:
            invalid_reasons.append("insufficient_cache_header_coverage")

    clocks: dict[str, float | None] = {}
    for field_name, metric_name in (
        ("setup_done_epoch_ms", "bench_setup_done_ms"),
        ("scenario_start_epoch_ms", "bench_scenario_start_ms"),
        ("window_start_epoch_ms", "bench_window_start_ms"),
        ("window_end_epoch_ms", "bench_window_end_ms"),
        ("teardown_epoch_ms", "bench_teardown_ms"),
    ):
        val, status = _parse_value_metric(metrics, metric_name)
        if status == "malformed":
            invalid_reasons.append(f"malformed_k6_metric:{metric_name}")
            clocks[field_name] = None
        else:
            clocks[field_name] = val

    if (
        clocks["window_start_epoch_ms"] is not None
        and clocks["window_end_epoch_ms"] is not None
        and clocks["window_end_epoch_ms"] <= clocks["window_start_epoch_ms"]
    ):
        invalid_reasons.append("invalid_k6_clock_window")

    has_valid_reqs = reqs is not None
    return {
        "valid": len(invalid_reasons) == 0,
        "invalid_reasons": sorted(set(invalid_reasons)),
        "active_steady_vus": active_vus if active_vus_status != "malformed" else None,
        "steady_reqs": reqs,
        "steady_playlist_reqs": playlist_reqs if has_valid_reqs else None,
        "steady_segment_reqs": segment_reqs if has_valid_reqs else None,
        "steady_errors": errors,
        "steady_pl_errors": pl_errors if has_valid_reqs else None,
        "steady_seg_errors": seg_errors if has_valid_reqs else None,
        "steady_network_errors": net_errors if has_valid_reqs else None,
        "error_rate_pct": error_rate_pct,
        "bytes": {
            "steady_client_payload_bytes": payload_bytes,
            "steady_segment_payload_bytes": seg_payload_bytes,
            "steady_client_payload_mib": payload_mib,
            "steady_client_payload_mbps": payload_mbps,
            "steady_payload_byte_gaps": byte_gaps if byte_gaps_status != "malformed" else None,
            "full_run_wire_rx_bytes": full_run_wire_rx,
            "accounting_valid": byte_accounting_valid,
        },
        "playlist_ms": playlist_ms,
        "segment_ms": segment_ms,
        "cache": {
            "overall": overall_cache,
            "playlist": playlist_cache,
            "segment": segment_cache,
        },
        "clocks": clocks,
    }


def _build_container_window_record(
    snap_t0: dict,
    snap_t1: dict,
    window_start_epoch_ms: float | None,
    window_end_epoch_ms: float | None,
    k6_teardown_epoch_ms: float | None,
    max_clock_drift_ms: float,
    max_snapshot_ms: float,
    label: str,
) -> tuple[dict, list[str]]:
    t0_epoch = _parse_non_neg_finite(snap_t0.get("epoch_ms_mid"))
    t1_epoch = _parse_non_neg_finite(snap_t1.get("epoch_ms_mid"))
    t0_mono = _finite_or_none(snap_t0.get("mono_mid"))
    t1_mono = _finite_or_none(snap_t1.get("mono_mid"))
    t0_dur = _parse_non_neg_finite(snap_t0.get("snap_duration_ms"))
    t1_dur = _parse_non_neg_finite(snap_t1.get("snap_duration_ms"))
    reasons: list[str] = []

    if t0_epoch is None or t1_epoch is None or t0_mono is None or t1_mono is None or t0_dur is None or t1_dur is None:
        reasons.append(f"{label}_invalid_clock_snapshot")
        return {
            "t0_epoch_ms": round(t0_epoch, 2) if t0_epoch is not None else None,
            "t1_epoch_ms": round(t1_epoch, 2) if t1_epoch is not None else None,
            "elapsed_s": None,
            "t0_snap_duration_ms": t0_dur,
            "t1_snap_duration_ms": t1_dur,
            "start_drift_ms": None,
            "end_drift_ms": None,
        }, reasons

    elapsed_s = round(t1_mono - t0_mono, 3)
    start_drift = round(t0_epoch - window_start_epoch_ms, 2) if window_start_epoch_ms is not None else None
    end_drift = round(t1_epoch - window_end_epoch_ms, 2) if window_end_epoch_ms is not None else None

    if t0_dur > max_snapshot_ms or t1_dur > max_snapshot_ms:
        reasons.append(f"{label}_snapshot_stalled")
    if start_drift is None or end_drift is None or abs(start_drift) > max_clock_drift_ms or abs(end_drift) > max_clock_drift_ms:
        reasons.append(f"{label}_clock_drift_exceeded")
    if k6_teardown_epoch_ms is not None and t1_epoch > k6_teardown_epoch_ms:
        reasons.append(f"{label}_sampling_overrun_past_k6_teardown")

    record = {
        "t0_epoch_ms": round(t0_epoch, 2),
        "t1_epoch_ms": round(t1_epoch, 2),
        "elapsed_s": elapsed_s,
        "t0_snap_duration_ms": t0_dur,
        "t1_snap_duration_ms": t1_dur,
        "start_drift_ms": start_drift,
        "end_drift_ms": end_drift,
    }
    return record, reasons


def evaluate_window_alignment(
    *,
    warmup_s: int,
    duration_s: int,
    window_start_epoch_ms: float,
    window_end_epoch_ms: float,
    k6_clocks: dict,
    k6_exited_before_t1: bool,
    origin_t0: dict,
    origin_t1: dict,
    edge_t0: dict | None = None,
    edge_t1: dict | None = None,
    max_clock_drift_ms: float = DEFAULT_MAX_CLOCK_DRIFT_MS,
    max_snapshot_ms: float = DEFAULT_MAX_SNAPSHOT_DURATION_MS,
) -> tuple[dict, list[str]]:
    """Build explicit window/drift metadata and validate clock alignment across Python, k6, and containers."""
    reasons: list[str] = []
    safe_clocks = k6_clocks if isinstance(k6_clocks, dict) else {}

    def read_clock(key: str) -> float | None:
        raw = safe_clocks.get(key)
        if raw is None:
            return None
        val = _parse_non_neg_finite(raw)
        if val is None:
            reasons.append("malformed_k6_lifecycle_clocks")
        return val

    setup_ms = read_clock("setup_done_epoch_ms")
    scen_ms = read_clock("scenario_start_epoch_ms")
    win_start_clock = read_clock("window_start_epoch_ms")
    win_end_clock = read_clock("window_end_epoch_ms")
    teardown_ms = read_clock("teardown_epoch_ms")
    req_win_start = _parse_non_neg_finite(window_start_epoch_ms)
    req_win_end = _parse_non_neg_finite(window_end_epoch_ms)
    if req_win_start is None or req_win_end is None or req_win_end <= req_win_start:
        reasons.append("invalid_requested_window")

    skew_ms = round(scen_ms - setup_ms, 2) if setup_ms is not None and scen_ms is not None else None

    if k6_exited_before_t1:
        reasons.append("k6_exited_before_window_end")
    if scen_ms is None or teardown_ms is None:
        reasons.append("missing_k6_lifecycle_clocks")
    if scen_ms is not None and req_win_start is not None and scen_ms > req_win_start:
        reasons.append("setup_delay_exceeded_warmup")
    if teardown_ms is not None and req_win_end is not None and teardown_ms < req_win_end:
        reasons.append("k6_teardown_before_window_end")

    origin_rec, origin_reasons = _build_container_window_record(
        origin_t0,
        origin_t1,
        req_win_start,
        req_win_end,
        teardown_ms,
        max_clock_drift_ms,
        max_snapshot_ms,
        "origin",
    )
    reasons.extend(origin_reasons)

    edge_rec = None
    if edge_t0 is not None and edge_t1 is not None:
        edge_rec, edge_reasons = _build_container_window_record(
            edge_t0,
            edge_t1,
            req_win_start,
            req_win_end,
            teardown_ms,
            max_clock_drift_ms,
            max_snapshot_ms,
            "edge",
        )
        reasons.extend(edge_reasons)

    windows = {
        "requested": {
            "warmup_s": warmup_s,
            "duration_s": duration_s,
            "window_start_epoch_ms": req_win_start,
            "window_end_epoch_ms": req_win_end,
            "max_clock_drift_ms": _parse_positive_finite(max_clock_drift_ms),
            "max_snapshot_duration_ms": _parse_positive_finite(max_snapshot_ms),
        },
        "k6": {
            "setup_done_epoch_ms": setup_ms,
            "scenario_start_epoch_ms": scen_ms,
            "window_start_epoch_ms": win_start_clock,
            "window_end_epoch_ms": win_end_clock,
            "teardown_epoch_ms": teardown_ms,
            "setup_to_scenario_skew_ms": skew_ms,
            "exited_before_t1": bool(k6_exited_before_t1),
        },
        "origin": origin_rec,
        "edge": edge_rec,
    }
    return windows, sorted(set(reasons))


def classify_hls_sessions(items: list[dict], live_path: str, probe_subject: str = PROBE_SUBJECT) -> dict:
    """Separate viewer, probe, and CDN sessions cleanly without blind count subtraction."""
    path_items = [item for item in items if item.get("path") == live_path]
    cdn_sessions = [item for item in path_items if item.get("isCDN") is True]
    probe_sessions = [
        item for item in path_items if item.get("isCDN") is not True and item.get("user") == probe_subject
    ]
    viewer_sessions = [
        item for item in path_items if item.get("isCDN") is not True and item.get("user") != probe_subject
    ]
    return {
        "total_sessions": len(path_items),
        "viewer_sessions": len(viewer_sessions),
        "probe_sessions": len(probe_sessions),
        "cdn_sessions": len(cdn_sessions),
        "probe_session_ids": [item.get("id") for item in probe_sessions if item.get("id")],
    }


def cleanup_legacy_probe_sessions(live_path: str, probe_subject: str = PROBE_SUBJECT, fetch_json=None) -> dict:
    """Kick only non-CDN probe sessions in legacy mode and confirm zero probe sessions remain."""
    if fetch_json is None:
        fetch_json = http_json
    items = list_all_hls_sessions(fetch_json=fetch_json)
    classified = classify_hls_sessions(items, live_path, probe_subject)
    kicked = 0
    for sid in classified["probe_session_ids"]:
        st, _ = fetch_json(
            f"http://127.0.0.1:{ORIGIN_PORT_CONTROL}/v3/hls/sessions/kick/{quote(str(sid), safe='')}",
            method="POST",
        )
        if st not in (200, 404):
            raise RuntimeError(f"Failed to kick legacy probe session {sid}: status={st}")
        kicked += 1

    def probe_gone():
        current = classify_hls_sessions(list_all_hls_sessions(fetch_json=fetch_json), live_path, probe_subject)
        return current["probe_sessions"] == 0

    wait_for(probe_gone, timeout=10.0, message="Legacy probe session remained active after kick")
    return {"kicked": kicked, "remaining_probe_sessions": 0}


def evaluate_run_validity(
    *,
    mode: str,
    target_vus: int,
    origin_stats: dict,
    edge_stats: dict | None,
    k6_stats: dict,
    window_reasons: list[str],
    ingest_info: dict,
    hooks_cleared: bool,
    origin_callback_logs: list[str],
    legacy_probe_cleanup: dict | None,
    mediamtx_info: dict,
) -> dict:
    """Determine strict data validity for a benchmark run."""
    reasons: list[str] = list(window_reasons)
    warnings: list[str] = []

    if not origin_stats["valid"]:
        reasons.extend([f"origin_{r}" for r in origin_stats["reasons"]])
    elif _parse_positive_finite(origin_stats.get("measured_s")) is None:
        reasons.append("origin_invalid_measured_interval")
    if mode == "edge":
        if edge_stats is None or not edge_stats["valid"]:
            reasons.extend([f"edge_{r}" for r in (edge_stats["reasons"] if edge_stats else ["missing"])])
        elif _parse_positive_finite(edge_stats.get("measured_s")) is None:
            reasons.append("edge_invalid_measured_interval")
    if not k6_stats["valid"]:
        reasons.extend(k6_stats["invalid_reasons"])
    active_vus = k6_stats.get("active_steady_vus")
    if not isinstance(active_vus, int) or isinstance(active_vus, bool) or active_vus < target_vus:
        reasons.append(f"incomplete_active_vus:{active_vus if active_vus is not None else 'N/A'}/{target_vus}")
    if not hooks_cleared:
        reasons.append("hooks_not_cleared")
    if origin_callback_logs:
        reasons.append("backend_callback_detected")
    if not ingest_info.get("ffmpeg_alive"):
        reasons.append("ffmpeg_dead")
    if not (ingest_info.get("online_start") and ingest_info.get("online_end") and ingest_info.get("online_sampled_all")):
        reasons.append("ingest_unhealthy")
    if (ingest_info.get("bytes_delta") or 0) <= 0:
        reasons.append("ingest_no_byte_progress")
    if mode == "legacy" and (
        legacy_probe_cleanup is None
        or legacy_probe_cleanup.get("remaining_probe_sessions", 1) != 0
        or mediamtx_info.get("probe_sessions_max", 0) > 0
    ):
        reasons.append("lingering_legacy_probe_session")
    if mode == "edge" and mediamtx_info.get("cdn_sessions_max", 0) != 1:
        reasons.append(f"expected_single_cdn_session:got_{mediamtx_info.get('cdn_sessions_max')}")

    deduped_reasons = sorted(set(reasons))
    return {"valid": len(deduped_reasons) == 0, "reasons": deduped_reasons, "warnings": warnings}


def _origin_mbps_or_rate(stats: dict | None) -> float | None:
    if not isinstance(stats, dict):
        return None
    direct = _finite_or_none(stats.get("tx_mbps"))
    if direct is not None and direct >= 0.0:
        return direct
    tx_bytes = _parse_positive_finite(stats.get("tx_bytes"))
    measured_s = _parse_positive_finite(stats.get("measured_s"))
    if tx_bytes is not None and measured_s is not None:
        return round((tx_bytes * 8.0) / (measured_s * 1_000_000.0), 3)
    return None


def build_comparison_rows(runs: list[dict]) -> list[dict]:
    """Pair legacy vs edge runs by VU tier using byte-rate normalization; suppress savings if invalid."""
    by_vu: dict[int, dict[str, dict]] = {}
    for run in runs:
        by_vu.setdefault(int(run["vus"]), {})[run["mode"]] = run

    comparisons: list[dict] = []
    for vus in sorted(by_vu):
        pair = by_vu[vus]
        legacy = pair.get("legacy")
        edge = pair.get("edge")
        if not legacy or not edge:
            continue

        leg_valid = bool((legacy.get("validity") or {}).get("valid"))
        edge_valid = bool((edge.get("validity") or {}).get("valid"))
        invalid_reasons: list[str] = []
        if not leg_valid:
            invalid_reasons.extend([f"legacy:{r}" for r in (legacy.get("validity") or {}).get("reasons", [])])
        if not edge_valid:
            invalid_reasons.extend([f"edge:{r}" for r in (edge.get("validity") or {}).get("reasons", [])])

        leg_origin = legacy.get("origin") or {}
        edge_origin = edge.get("origin") or {}
        edge_container = edge.get("edge") or None

        leg_tx = _parse_positive_finite(leg_origin.get("tx_bytes"))
        edge_tx = _parse_positive_finite(edge_origin.get("tx_bytes"))
        leg_measured_s = _parse_positive_finite(leg_origin.get("measured_s"))
        edge_measured_s = _parse_positive_finite(edge_origin.get("measured_s"))

        if leg_measured_s is None:
            invalid_reasons.append("legacy:invalid_measured_interval")
        if edge_measured_s is None:
            invalid_reasons.append("edge:invalid_measured_interval")

        leg_k6 = legacy.get("k6") or {}
        edge_k6 = edge.get("k6") or {}
        leg_reqs = ((leg_k6.get("cache") or {}).get("overall") or {}).get("est_origin_fetches")
        edge_reqs = ((edge_k6.get("cache") or {}).get("overall") or {}).get("est_origin_fetches")

        can_compare = (
            leg_valid
            and edge_valid
            and leg_tx is not None
            and edge_tx is not None
            and leg_measured_s is not None
            and edge_measured_s is not None
        )
        if not can_compare and leg_valid and edge_valid and leg_measured_s is not None and edge_measured_s is not None:
            invalid_reasons.append("missing_origin_bytes_for_comparison")

        if can_compare:
            leg_rate_bps = leg_tx / leg_measured_s
            edge_rate_bps = edge_tx / edge_measured_s
            reduction_pct = round((1.0 - (edge_rate_bps / leg_rate_bps)) * 100.0, 2)
            if reduction_pct == 0.0:
                reduction_pct = 0.0
            factor = round(leg_rate_bps / edge_rate_bps, 2)
        else:
            reduction_pct = None
            factor = None

        req_reduction_pct = (
            round((1.0 - (edge_reqs / leg_reqs)) * 100.0, 2)
            if (
                can_compare
                and isinstance(leg_reqs, int)
                and not isinstance(leg_reqs, bool)
                and isinstance(edge_reqs, int)
                and not isinstance(edge_reqs, bool)
                and leg_reqs > 0
                and edge_reqs >= 0
            )
            else None
        )

        edge_origin_cpu = _finite_or_none(edge_origin.get("avg_cpu_pct"))
        edge_cpu = _finite_or_none(edge_container.get("avg_cpu_pct")) if isinstance(edge_container, dict) else None
        edge_total_cpu = (
            round(edge_origin_cpu + edge_cpu, 2)
            if can_compare and edge_origin_cpu is not None and edge_cpu is not None
            else None
        )

        comparisons.append({
            "vus": vus,
            "comparison_valid": can_compare,
            "invalid_reasons": sorted(set(invalid_reasons)),
            "legacy_origin_mbps": _origin_mbps_or_rate(leg_origin),
            "edge_origin_mbps": _origin_mbps_or_rate(edge_origin),
            "edge_viewer_mbps": _origin_mbps_or_rate(edge_container),
            "origin_egress_reduction_pct": reduction_pct,
            "origin_egress_factor": factor,
            "origin_fetch_reduction_pct_est": req_reduction_pct,
            "legacy_viewer_sessions_max": (legacy.get("mediamtx") or {}).get("viewer_sessions_max"),
            "edge_viewer_sessions_max": (edge.get("mediamtx") or {}).get("viewer_sessions_max"),
            "edge_cdn_sessions_max": (edge.get("mediamtx") or {}).get("cdn_sessions_max"),
            "legacy_origin_cpu_pct": _finite_or_none(leg_origin.get("avg_cpu_pct")),
            "edge_origin_cpu_pct": edge_origin_cpu,
            "edge_total_cpu_pct": edge_total_cpu,
            "edge_seg_strict_hit_pct": _finite_or_none(((edge_k6.get("cache") or {}).get("segment") or {}).get("strict_hit_pct")),
            "edge_seg_cache_served_pct": _finite_or_none(((edge_k6.get("cache") or {}).get("segment") or {}).get("cache_served_pct")),
            "legacy_seg_p95_ms": _finite_or_none((leg_k6.get("segment_ms") or {}).get("p95")),
            "edge_seg_p95_ms": _finite_or_none((edge_k6.get("segment_ms") or {}).get("p95")),
        })
    return comparisons


def _fmt_num(val, suffix: str = "") -> str:
    return f"{val}{suffix}" if val is not None else "N/A"


def render_markdown_report(report: dict) -> str:
    """Format benchmark JSON results as a clean Markdown report."""
    meta = report["meta"]
    lines = [
        "# HLS Edge CDN vs Legacy Direct-Origin Benchmark Report",
        "",
        f"- **Generated (UTC):** `{meta['generated_at']}`",
        f"- **Git branch / commit:** `{meta['git_branch']}` (`{meta['git_commit']}`)",
        f"- **Source stream:** `{meta['resolution']} @ {meta['fps']}fps`, measured clip bitrate `{meta['source_bitrate_mbps']} Mbps` (`{meta['clip_seconds']}s` GOP 2s loop)",
        f"- **Window & Clock Tolerance:** `{meta['warmup_s']}s` warm-up + `{meta['duration_s']}s` steady-state (poll `{meta['poll_interval_s']}s`, max drift `{meta['max_clock_drift_ms']}ms`, CCU `false`)",
        f"- **Container CPU caps:** origin=`{meta['origin_cpus'] or 'unlimited'}`, edge=`{meta['edge_cpus'] or 'unlimited'}`",
        "",
        "## Per-Run Measurements",
        "",
        "| Mode | VUs | Valid | Origin Kernel TX | Edge Kernel TX | Steady Client Payload | Est. Origin Fetches / Total Reqs | .mp4 Strict HIT / Cache-Served | Coverage | HLS Sessions (Viewer/Probe/CDN) | :8888 TCP Max | Origin CPU% | Edge CPU% | Seg p50/p95/p99 (ms) | Error % |",
        "| --- | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |",
    ]

    for run in report["runs"]:
        origin = run.get("origin") or {}
        edge = run.get("edge")
        k6 = run.get("k6") or {}
        k6_bytes = k6.get("bytes") or {}
        mtx = run.get("mediamtx") or {}
        seg = k6.get("segment_ms") or {}
        cache = k6.get("cache") or {}
        ov = cache.get("overall") or {}
        seg_c = cache.get("segment") or {}
        validity = run.get("validity") or {}
        valid_str = "PASS" if validity.get("valid") else f"FAIL ({', '.join(validity.get('reasons') or [])})"

        origin_out = f"{origin.get('tx_mbps')} Mbps ({origin.get('tx_mib')} MiB)" if origin.get("tx_mbps") is not None else "N/A"
        edge_out = f"{edge.get('tx_mbps')} Mbps ({edge.get('tx_mib')} MiB)" if edge and edge.get("tx_mbps") is not None else ("—" if edge is None else "N/A")
        payload_col = (
            f"{k6_bytes.get('steady_client_payload_mbps')} Mbps ({k6_bytes.get('steady_client_payload_mib')} MiB)"
            if k6_bytes.get("steady_client_payload_mib") is not None
            else "N/A"
        )
        req_col = f"{_fmt_num(ov.get('est_origin_fetches'))} / {_fmt_num(k6.get('steady_reqs'))}"
        hit_col = (
            f"{_fmt_num(seg_c.get('strict_hit_pct'), '%')} / {_fmt_num(seg_c.get('cache_served_pct'), '%')}"
            if run.get("mode") == "edge"
            else "—"
        )
        cov_col = _fmt_num(ov.get("header_coverage_pct"), "%") if run.get("mode") == "edge" else "—"
        sess_col = (
            f"{_fmt_num(mtx.get('viewer_sessions_max'))} / "
            f"{_fmt_num(mtx.get('probe_sessions_max'))} / "
            f"{_fmt_num(mtx.get('cdn_sessions_max'))}"
        )
        lat_col = f"{_fmt_num(seg.get('p50'))} / {_fmt_num(seg.get('p95'))} / {_fmt_num(seg.get('p99'))}"

        lines.append(
            f"| {run['mode']} | {run['vus']} | {valid_str} | {origin_out} | {edge_out} | {payload_col} "
            f"| {req_col} | {hit_col} | {cov_col} | {sess_col} | {_fmt_num(origin.get('tcp_8888_estab_max'))} "
            f"| {_fmt_num(origin.get('avg_cpu_pct'), '%')} | {_fmt_num(edge.get('avg_cpu_pct'), '%') if edge else '—'} "
            f"| {lat_col} | {_fmt_num(k6.get('error_rate_pct'), '%')} |"
        )

    comparisons = report.get("comparisons") or []
    if comparisons:
        lines.extend([
            "",
            "## A/B Comparison Summary (Legacy vs Edge CDN)",
            "",
            "| VUs | Comparison Valid | Origin Egress (Legacy -> Edge) | Origin Egress Reduction | Edge Viewer Egress | Est. Origin Fetch Reduction | Viewer/CDN Sessions | Origin CPU% (Legacy -> Edge / Total) | .mp4 Strict HIT / Served | Seg p95 (ms) |",
            "| ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |",
        ])
        for row in comparisons:
            if row["comparison_valid"]:
                valid_col = "PASS"
                red_col = f"**{row['origin_egress_reduction_pct']}% ({row['origin_egress_factor']}x)**"
            else:
                valid_col = f"INVALID ({', '.join(row['invalid_reasons'])})"
                red_col = "N/A"
            lines.append(
                f"| {row['vus']} | {valid_col} "
                f"| {_fmt_num(row['legacy_origin_mbps'])} -> {_fmt_num(row['edge_origin_mbps'])} Mbps "
                f"| {red_col} "
                f"| {_fmt_num(row['edge_viewer_mbps'], ' Mbps')} "
                f"| {_fmt_num(row['origin_fetch_reduction_pct_est'], '%')} "
                f"| {_fmt_num(row['legacy_viewer_sessions_max'])} -> {_fmt_num(row['edge_viewer_sessions_max'])} ({_fmt_num(row['edge_cdn_sessions_max'])} CDN) "
                f"| {_fmt_num(row['legacy_origin_cpu_pct'], '%')} -> {_fmt_num(row['edge_origin_cpu_pct'], '%')} (total {_fmt_num(row['edge_total_cpu_pct'], '%')}) "
                f"| {_fmt_num(row['edge_seg_strict_hit_pct'], '%')} / {_fmt_num(row['edge_seg_cache_served_pct'], '%')} "
                f"| {_fmt_num(row['legacy_seg_p95_ms'])} -> {_fmt_num(row['edge_seg_p95_ms'])} |"
            )

    lines.extend([
        "",
        "## Methodology & Metric Conventions",
        "",
        "- **Window cohorts vs kernel interval:** `k6` steady metrics count HTTP requests **started** inside `[window_start, window_end)`, draining slow in-flight requests cleanly via `gracefulStop`. Container `tx_bytes`/`cpu_usec` are normalized strictly by each container's own measured `[t0_mid, t1_mid]` snapshot interval.",
        "- **Payload vs wire TX:** `Steady Client Payload` sums exact decoded HTTP entity payload bytes (including chunked MP4 without `Content-Length`) for steady requests; `Origin Kernel TX` / `Edge Kernel TX` measure Linux NIC `eth0` wire TX bytes; JSON `full_run_wire_rx_bytes` tracks k6 full-run `data_received` (warm-up inclusive) and is never labeled steady.",
        "- **Cache classification & estimates:** `Strict HIT` (`HIT` only) is reported separately from `Cache-Served` (`HIT + STALE + UPDATING`) over `total_reqs` (`N/A` if header coverage `< 95%`). `Est. Origin Fetches` infers upstream attempts from `X-Cache-Status` (including non-200 responses with cache headers) rather than claiming an origin access log counter.",
        "- **Ingest liveness:** `online_throughout` is checked at `T0`, `T1`, and periodic ~2s samples; it verifies sampled continuity rather than uninterrupted microsecond-level state between polls.",
        "",
    ])
    return "\n".join(lines)


def make_opener() -> object:
    jar = http.cookiejar.CookieJar()
    return build_opener(ProxyHandler({}), HTTPCookieProcessor(jar))


def http_get(opener, url: str, token: str | None = None, origin: str | None = None, timeout: float = 8.0):
    headers: dict[str, str] = {}
    if token is not None:
        headers["Authorization"] = f"Bearer {token}"
    if origin is not None:
        headers["Origin"] = origin
    req = Request(url, headers=headers, method="GET")
    try:
        with opener.open(req, timeout=timeout) as resp:
            return resp.status, {k.lower(): v for k, v in resp.headers.items()}, resp.read(), resp.geturl()
    except HTTPError as err:
        body = err.read()
        hdrs = {k.lower(): v for k, v in err.headers.items()}
        err.close()
        return err.code, hdrs, body, url


def http_json(url: str, method: str = "GET", payload: dict | None = None, timeout: float = 5.0):
    opener = build_opener(ProxyHandler({}))
    data = json.dumps(payload).encode() if payload is not None else None
    headers = {"Content-Type": "application/json"} if payload is not None else {}
    req = Request(url, data=data, headers=headers, method=method)
    with opener.open(req, timeout=timeout) as resp:
        raw = resp.read()
        return resp.status, json.loads(raw) if raw else None


def wait_for(predicate, timeout: float = 20.0, message: str = "Timed out"):
    deadline = time.monotonic() + timeout
    last_error = None
    while time.monotonic() < deadline:
        try:
            value = predicate()
            if value:
                return value
            last_error = None
        except (URLError, http.client.HTTPException, TimeoutError, OSError, json.JSONDecodeError) as err:
            last_error = err
        time.sleep(0.25)
    if last_error is not None:
        raise RuntimeError(f"{message} ({type(last_error).__name__}: {last_error})") from last_error
    raise RuntimeError(message)


def docker_read_telemetry_timed(
    container_name: str,
    timeout: float = 15.0,
    mono_fn=time.monotonic,
    wall_ms_fn=lambda: time.time() * 1000.0,
) -> dict:
    mono_before = mono_fn()
    epoch_before = wall_ms_fn()
    proc = subprocess.run(
        ["docker", "exec", container_name, "sh", "-c", CONTAINER_TELEMETRY_CMD],
        capture_output=True,
        text=True,
        check=True,
        timeout=timeout,
    )
    mono_after = mono_fn()
    epoch_after = wall_ms_fn()
    parsed = parse_container_telemetry(proc.stdout)
    return make_timed_snapshot(parsed, mono_before, mono_after, epoch_before, epoch_after)


def capture_snapshots_parallel(container_names: list[str], reader=docker_read_telemetry_timed) -> dict[str, dict]:
    if len(container_names) == 1:
        name = container_names[0]
        return {name: reader(name)}
    with ThreadPoolExecutor(max_workers=len(container_names)) as pool:
        futures = {name: pool.submit(reader, name) for name in container_names}
        return {name: fut.result() for name, fut in futures.items()}


def try_read_telemetry(container_name: str, reader=docker_read_telemetry_timed) -> dict | None:
    """Best-effort mid-window sample so transient docker exec stalls do not abort long runs."""
    try:
        return reader(container_name)
    except (subprocess.TimeoutExpired, subprocess.CalledProcessError):
        return None


def read_container_logs(container_name: str) -> str:
    proc = subprocess.run(
        ["docker", "logs", container_name],
        capture_output=True,
        text=True,
        timeout=10,
    )
    return (proc.stdout or "") + "\n" + (proc.stderr or "")


def ensure_prerequisites(modes: list[str], build_edge: bool) -> str:
    for tool in ("docker", "k6", "ffmpeg", "ffprobe", "openssl"):
        if not shutil.which(tool):
            raise SystemExit(f"Required tool not found in PATH: {tool}")

    docker_check = subprocess.run(["docker", "info"], stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True)
    if docker_check.returncode != 0:
        raise SystemExit(f"Docker daemon is not running or inaccessible: {docker_check.stderr.strip()}")

    server_image = SERVER_IMAGE_PRIMARY
    if subprocess.run(["docker", "image", "inspect", server_image], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode != 0:
        if subprocess.run(["docker", "image", "inspect", SERVER_IMAGE_FALLBACK], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0:
            server_image = SERVER_IMAGE_FALLBACK
        else:
            print(f"Building {SERVER_IMAGE_PRIMARY} ...", flush=True)
            subprocess.run(
                ["docker", "build", "-t", SERVER_IMAGE_PRIMARY, "-f", str(REPO_ROOT / "media-server/docker/Dockerfile"), str(REPO_ROOT)],
                check=True,
            )

    if "edge" in modes:
        edge_exists = subprocess.run(["docker", "image", "inspect", EDGE_IMAGE_TAG], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0
        if build_edge or not edge_exists:
            print(f"Building {EDGE_IMAGE_TAG} ...", flush=True)
            subprocess.run(["docker", "build", "-t", EDGE_IMAGE_TAG, str(REPO_ROOT / "media-edge")], check=True)

    return server_image


def generate_benchmark_clip(dest_path: Path, resolution: str, fps: int, bitrate: str, clip_seconds: int) -> float:
    """Create a deterministic CBR H.264/AAC clip once for bit-identical RTMP looping."""
    gop = fps * 2
    match = re.match(r"^(\d+)([kKmM])?$", bitrate.strip())
    if not match:
        raise ValueError(f"Unsupported bitrate format: {bitrate}")
    num = int(match.group(1))
    unit = (match.group(2) or "").lower()
    kbps = num * 1000 if unit == "m" else num
    bufsize = f"{kbps * 2}k"
    rate_str = f"{kbps}k"

    print(f"Generating {clip_seconds}s benchmark clip ({resolution}@{fps}fps, video={rate_str}, audio=128k) ...", flush=True)
    subprocess.run(
        [
            "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
            "-f", "lavfi", "-i", f"testsrc2=size={resolution}:rate={fps}",
            "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
            "-t", str(clip_seconds),
            "-vf", "format=yuv420p,noise=alls=12:allf=t",
            "-c:v", "libx264", "-preset", "veryfast", "-tune", "zerolatency",
            "-b:v", rate_str, "-minrate", rate_str, "-maxrate", rate_str, "-bufsize", bufsize,
            "-g", str(gop), "-keyint_min", str(gop), "-sc_threshold", "0",
            "-force_key_frames", "expr:gte(t,n_forced*2)",
            "-c:a", "aac", "-b:a", "128k",
            "-movflags", "+faststart",
            str(dest_path),
        ],
        stdin=subprocess.DEVNULL,
        check=True,
    )
    probe = subprocess.run(
        ["ffprobe", "-v", "error", "-show_entries", "format=bit_rate", "-of", "json", str(dest_path)],
        capture_output=True,
        text=True,
        check=True,
    )
    bit_rate = int(json.loads(probe.stdout)["format"]["bit_rate"])
    return round(bit_rate / 1_000_000, 3)


def wait_stream_ready(playback_url: str, token: str) -> None:
    """Wait until master playlist, rendition playlists, init map, and >=2 segments exist."""
    opener = make_opener()

    def ready():
        st, _, body, eff_url = http_get(opener, playback_url, token=token, origin=DEFAULT_ALLOWED_ORIGIN)
        if st != 200 or not body.startswith(b"#EXTM3U"):
            return False
        text = body.decode(errors="ignore")
        variants = [ln.strip() for ln in text.splitlines() if ln.strip() and not ln.startswith("#")]
        variants += re.findall(r'#EXT-X-MEDIA:[^\n]*URI="([^"]+)"', text)
        variants = list(dict.fromkeys(variants))
        if not variants:
            return False
        for variant in variants:
            pl_url = urljoin(eff_url, variant)
            pst, _, pbody, _ = http_get(opener, pl_url, token=token, origin=DEFAULT_ALLOWED_ORIGIN)
            if pst != 200 or b"#EXT-X-MAP:" not in pbody:
                return False
            ptext = pbody.decode(errors="ignore")
            segs = [ln.strip() for ln in ptext.splitlines() if ln.strip() and not ln.startswith("#")]
            if len(segs) < 2:
                return False
        return True

    wait_for(ready, timeout=25.0, message="HLS playlists/segments did not stabilize before benchmark")


def list_all_hls_sessions(fetch_json=http_json) -> list[dict]:
    """Fetch every page of MediaMTX HLS sessions (default page size is 100)."""
    items: list[dict] = []
    page = 0
    while True:
        _, sess_data = fetch_json(
            f"http://127.0.0.1:{ORIGIN_PORT_CONTROL}/v3/hls/sessions/list?page={page}&itemsPerPage=500"
        )
        data = sess_data or {}
        items.extend(data.get("items") or [])
        page_count = int(data.get("pageCount", 0) or 0)
        page += 1
        if page >= page_count:
            break
    return items


def poll_mediamtx_state(live_path: str, ingest_path: str) -> dict:
    all_sessions = list_all_hls_sessions()
    classified = classify_hls_sessions(all_sessions, live_path, PROBE_SUBJECT)
    _, ingest_data = http_json(f"http://127.0.0.1:{ORIGIN_PORT_CONTROL}/v3/paths/get/{quote(ingest_path, safe='/')}")
    return {
        "total_sessions": classified["total_sessions"],
        "viewer_sessions": classified["viewer_sessions"],
        "probe_sessions": classified["probe_sessions"],
        "cdn_sessions": classified["cdn_sessions"],
        "ingest_online": bool((ingest_data or {}).get("online")),
        "ingest_bytes": int((ingest_data or {}).get("bytesReceived", 0) or 0),
    }


def terminate_process(proc: subprocess.Popen | None) -> None:
    if proc is None or proc.poll() is not None:
        return
    proc.terminate()
    try:
        proc.wait(timeout=4)
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.wait(timeout=4)


def assemble_run_result(
    *,
    mode: str,
    vus: int,
    warmup_s: int,
    duration_s: int,
    window_start_epoch_ms: float,
    window_end_epoch_ms: float,
    k6_exited_before_t1: bool,
    origin_t0: dict,
    origin_t1: dict,
    origin_mem_samples: list[int],
    origin_tcp_samples: list[int],
    edge_t0: dict | None,
    edge_t1: dict | None,
    edge_mem_samples: list[int],
    edge_tcp_samples: list[int],
    mediamtx_info: dict,
    ingest_info: dict,
    hooks_cleared: bool,
    origin_callback_logs: list[str],
    legacy_probe_cleanup: dict | None,
    summary_path: Path,
    max_clock_drift_ms: float = DEFAULT_MAX_CLOCK_DRIFT_MS,
    max_snapshot_ms: float = DEFAULT_MAX_SNAPSHOT_DURATION_MS,
) -> dict:
    """Assemble run telemetry, k6 summary validation, window alignment, and validity without crashing."""
    origin_stats = compute_interval_stats(origin_t0, origin_t1, origin_mem_samples, origin_tcp_samples)
    edge_stats = (
        compute_interval_stats(edge_t0, edge_t1, edge_mem_samples, edge_tcp_samples)
        if edge_t0 and edge_t1
        else None
    )
    k6_summary, summary_error = load_k6_summary(summary_path)
    k6_stats = summarize_k6_metrics(
        k6_summary,
        mode,
        duration_s=float(duration_s),
        summary_error=summary_error,
    )

    windows, window_reasons = evaluate_window_alignment(
        warmup_s=warmup_s,
        duration_s=duration_s,
        window_start_epoch_ms=window_start_epoch_ms,
        window_end_epoch_ms=window_end_epoch_ms,
        k6_clocks=k6_stats["clocks"],
        k6_exited_before_t1=k6_exited_before_t1,
        origin_t0=origin_t0,
        origin_t1=origin_t1,
        edge_t0=edge_t0,
        edge_t1=edge_t1,
        max_clock_drift_ms=max_clock_drift_ms,
        max_snapshot_ms=max_snapshot_ms,
    )

    validity = evaluate_run_validity(
        mode=mode,
        target_vus=vus,
        origin_stats=origin_stats,
        edge_stats=edge_stats,
        k6_stats=k6_stats,
        window_reasons=window_reasons,
        ingest_info=ingest_info,
        hooks_cleared=hooks_cleared,
        origin_callback_logs=origin_callback_logs,
        legacy_probe_cleanup=legacy_probe_cleanup,
        mediamtx_info=mediamtx_info,
    )

    return {
        "mode": mode,
        "vus": vus,
        "validity": validity,
        "isolation": {
            "hooks_verified_empty": hooks_cleared,
            "origin_callback_matches": origin_callback_logs,
            "legacy_probe_cleanup": legacy_probe_cleanup,
        },
        "windows": windows,
        "origin": origin_stats,
        "edge": edge_stats,
        "k6": k6_stats,
        "mediamtx": mediamtx_info,
        "ingest": ingest_info,
    }


def run_single_benchmark(
    *,
    mode: str,
    vus: int,
    warmup_s: int,
    duration_s: int,
    poll_interval_s: float,
    max_clock_drift_ms: float,
    max_snapshot_ms: float,
    origin_cpus: float | None,
    edge_cpus: float | None,
    server_image: str,
    clip_path: Path,
    state_dir: Path,
    jwks_port: int,
    phase_state: dict,
    phase_event: threading.Event,
    legacy_yml_path: Path,
    edge_yml_path: Path,
    tmpdir_path: Path,
) -> dict:
    pid = os.getpid()
    suffix = f"{mode}-{vus}-{pid}-{uuid4().hex[:6]}"
    net_name = f"reallive-bench-net-{suffix}"
    origin_name = f"reallive-bench-origin-{suffix}"
    edge_name = f"reallive-bench-edge-{suffix}"
    cdn_secret = f"bench-cdn-{uuid4().hex}"

    ingest_id = str(uuid4())
    session_id = str(uuid4())
    ingest_path = f"ingest/{ingest_id}"
    live_path = f"live/{session_id}"

    pub_jwt = fixture.issue(state_dir, "publish", ingest_path, None)
    relay_jwt = fixture.issue(state_dir, "read", ingest_path, None, subject="relay-internal")
    probe_jwt = fixture.issue(state_dir, "read", live_path, 7200, subject=PROBE_SUBJECT)
    viewer_tokens = [fixture.issue(state_dir, "read", live_path, 7200, subject=str(uuid4())) for _ in range(vus)]

    tokens_file = tmpdir_path / f"tokens-{suffix}.json"
    summary_file = tmpdir_path / f"k6-summary-{suffix}.json"
    ffmpeg_log = tmpdir_path / f"ffmpeg-{suffix}.log"
    k6_stdout_log = tmpdir_path / f"k6-stdout-{suffix}.log"
    k6_stderr_log = tmpdir_path / f"k6-stderr-{suffix}.log"
    tokens_file.write_text(json.dumps(viewer_tokens))

    jwks_url = f"http://host.docker.internal:{jwks_port}/stream/internal/api/media/jwks"
    phase_url = f"http://127.0.0.1:{jwks_port}/bench/start"

    ff_proc = None
    k6_proc = None
    origin_created = False
    try:
        subprocess.run(["docker", "network", "create", net_name], check=True, stdout=subprocess.DEVNULL)

        origin_cmd = [
            "docker", "run", "-d",
            "--name", origin_name,
            "--network", net_name,
            "--network-alias", "media-server",
            "--add-host=host.docker.internal:host-gateway",
            "-p", f"127.0.0.1:{ORIGIN_PORT_RTMP}:1935",
            "-p", f"127.0.0.1:{ORIGIN_PORT_CONTROL}:9997",
        ]
        if mode == "legacy":
            origin_cmd.extend(["-p", f"127.0.0.1:{PLAYBACK_PORT}:8888"])
        if origin_cpus is not None:
            origin_cmd.extend(["--cpus", str(origin_cpus)])

        yml_path = legacy_yml_path if mode == "legacy" else edge_yml_path
        origin_cmd.extend([
            "-e", f"MTX_AUTHJWTJWKS={jwks_url}",
            "-e", "STREAM_CCU_ENABLED=false",
            "-e", "STREAM_MEDIA_CALLBACK_URL=",
            "-e", "STREAM_VIEWER_CALLBACK_URL=",
            "-e", "STREAM_MEDIA_STARTUP_CALLBACK_URL=",
        ])
        if mode == "edge":
            origin_cmd.extend(["-e", f"MTX_HLSCDNSECRET={cdn_secret}"])
        origin_cmd.extend([
            "-v", f"{yml_path}:/mediamtx.yml:ro",
            "--entrypoint", "/mediamtx",
            server_image,
            "/mediamtx.yml",
        ])
        subprocess.run(origin_cmd, check=True, stdout=subprocess.DEVNULL)
        origin_created = True

        if mode == "edge":
            edge_cmd = [
                "docker", "run", "-d",
                "--name", edge_name,
                "--network", net_name,
                "--add-host=host.docker.internal:host-gateway",
                "-p", f"127.0.0.1:{PLAYBACK_PORT}:8888",
                "--tmpfs", "/var/cache/openresty/hls:size=256m,mode=0755,uid=65534,gid=65534",
            ]
            if edge_cpus is not None:
                edge_cmd.extend(["--cpus", str(edge_cpus)])
            edge_cmd.extend([
                "-e", f"STREAM_MEDIA_JWKS_URL={jwks_url}",
                "-e", f"STREAM_MEDIA_ISSUER={fixture.ISSUER}",
                "-e", f"STREAM_MEDIA_AUDIENCE={fixture.AUDIENCE}",
                "-e", f"MEDIA_EDGE_ALLOWED_ORIGINS={DEFAULT_ALLOWED_ORIGIN}",
                "-e", f"MEDIA_EDGE_CDN_SECRET={cdn_secret}",
                EDGE_IMAGE_TAG,
            ])
            subprocess.run(edge_cmd, check=True, stdout=subprocess.DEVNULL)

        wait_for(
            lambda: http_json(f"http://127.0.0.1:{ORIGIN_PORT_CONTROL}/v3/info")[0] == 200,
            message="MediaMTX Control API did not become ready",
        )
        if mode == "edge":
            edge_opener = make_opener()
            wait_for(
                lambda: http_get(edge_opener, f"http://127.0.0.1:{PLAYBACK_PORT}/healthz")[0] == 200,
                message="media-edge /healthz did not become ready",
            )

        hook_checks = provision_benchmark_paths(ingest_path, live_path, relay_jwt)
        hooks_cleared = bool(hook_checks["ingest_hooks_cleared"] and hook_checks["live_hooks_cleared"])

        with ffmpeg_log.open("wb") as ff_err:
            ff_proc = subprocess.Popen(
                [
                    "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error",
                    "-stream_loop", "-1", "-re", "-i", str(clip_path),
                    "-c", "copy", "-f", "flv",
                    f"rtmp://127.0.0.1:{ORIGIN_PORT_RTMP}/{ingest_path}?token={pub_jwt}",
                ],
                stdin=subprocess.DEVNULL,
                stdout=subprocess.DEVNULL,
                stderr=ff_err,
            )

        master_url = f"http://127.0.0.1:{PLAYBACK_PORT}/{live_path}/index.m3u8"
        wait_stream_ready(master_url, probe_jwt)

        legacy_probe_cleanup = None
        if mode == "legacy":
            legacy_probe_cleanup = cleanup_legacy_probe_sessions(live_path, PROBE_SUBJECT)

        post_keepalive_ms = 1500
        graceful_stop_s = 12
        phase_state.clear()
        phase_event.clear()
        print(f"[{mode} | {vus} VUs] Launching k6 ({warmup_s}s warm-up + {duration_s}s steady) ...", flush=True)

        k6_env = dict(
            os.environ,
            MASTER_URL=master_url,
            TOKENS_FILE=str(tokens_file),
            ORIGIN_HEADER=DEFAULT_ALLOWED_ORIGIN,
            VUS=str(vus),
            WARMUP_MS=str(warmup_s * 1000),
            STEADY_MS=str(duration_s * 1000),
            POST_KEEPALIVE_MS=str(post_keepalive_ms),
            GRACEFUL_STOP_S=str(graceful_stop_s),
            POLL_INTERVAL_S=str(poll_interval_s),
            SUMMARY_FILE=str(summary_file),
            PHASE_URL=phase_url,
        )
        with k6_stdout_log.open("wb") as k6_out, k6_stderr_log.open("wb") as k6_err:
            k6_proc = subprocess.Popen(
                ["k6", "run", "--quiet", str(SCRIPT_DIR / "benchmark_hls_viewer.js")],
                env=k6_env,
                stdin=subprocess.DEVNULL,
                stdout=k6_out,
                stderr=k6_err,
            )

        setup_deadline = time.monotonic() + 20.0
        while not phase_event.wait(timeout=0.2):
            if k6_proc.poll() is not None:
                tail = k6_stderr_log.read_text(errors="ignore")[-500:]
                raise RuntimeError(f"k6 exited during startup ({k6_proc.returncode}): {tail.strip()}")
            if time.monotonic() >= setup_deadline:
                raise RuntimeError("k6 did not complete setup handshake within 20s")

        window_start_epoch_ms = float(phase_state["windowStartMs"])
        window_end_epoch_ms = float(phase_state["windowEndMs"])
        containers = [origin_name, edge_name] if mode == "edge" else [origin_name]

        # Wait accurately to shared window_start_epoch_ms while detecting any early k6 exit (even code 0).
        while True:
            rem_s = (window_start_epoch_ms - (time.time() * 1000.0)) / 1000.0
            if rem_s <= 0.0:
                break
            time.sleep(min(0.2, rem_s))
            if k6_proc.poll() is not None:
                raise RuntimeError(f"k6 exited prematurely during warm-up (rc={k6_proc.returncode})")

        snaps_t0 = capture_snapshots_parallel(containers)
        origin_t0 = snaps_t0[origin_name]
        edge_t0 = snaps_t0.get(edge_name)
        ingest_start = poll_mediamtx_state(live_path, ingest_path)

        origin_mem_samples: list[int] = [origin_t0["telemetry"]["values"]["mem_bytes"]] if "mem_bytes" in origin_t0["telemetry"]["values"] else []
        origin_tcp_samples: list[int] = [origin_t0["telemetry"]["values"]["tcp_8888_estab"]] if "tcp_8888_estab" in origin_t0["telemetry"]["values"] else []
        edge_mem_samples: list[int] = [edge_t0["telemetry"]["values"]["mem_bytes"]] if edge_t0 and "mem_bytes" in edge_t0["telemetry"]["values"] else []
        edge_tcp_samples: list[int] = [edge_t0["telemetry"]["values"]["tcp_8888_estab"]] if edge_t0 and "tcp_8888_estab" in edge_t0["telemetry"]["values"] else []

        viewer_session_samples: list[int] = [ingest_start["viewer_sessions"]]
        probe_session_samples: list[int] = [ingest_start["probe_sessions"]]
        cdn_session_samples: list[int] = [ingest_start["cdn_sessions"]]
        ingest_online_all = ingest_start["ingest_online"]

        last_docker_sample_epoch_ms = origin_t0["epoch_ms_mid"]
        k6_exited_before_t1 = False
        while True:
            rem_ms = window_end_epoch_ms - (time.time() * 1000.0)
            if rem_ms <= 0.0:
                break
            time.sleep(min(SAMPLE_INTERVAL_S, rem_ms / 1000.0))
            if k6_proc.poll() is not None:
                k6_exited_before_t1 = True
                break

            now_ms = time.time() * 1000.0
            if now_ms - last_docker_sample_epoch_ms >= 5000.0 and (window_end_epoch_ms - now_ms) >= 3000.0:
                last_docker_sample_epoch_ms = now_ms
                o_now = try_read_telemetry(origin_name)
                if o_now is not None and o_now["telemetry"]["valid"]:
                    origin_mem_samples.append(o_now["telemetry"]["values"]["mem_bytes"])
                    origin_tcp_samples.append(o_now["telemetry"]["values"]["tcp_8888_estab"])
                if mode == "edge":
                    e_now = try_read_telemetry(edge_name)
                    if e_now is not None and e_now["telemetry"]["valid"]:
                        edge_mem_samples.append(e_now["telemetry"]["values"]["mem_bytes"])
                        edge_tcp_samples.append(e_now["telemetry"]["values"]["tcp_8888_estab"])

            if (window_end_epoch_ms - (time.time() * 1000.0)) >= 400.0:
                try:
                    mtx_now = poll_mediamtx_state(live_path, ingest_path)
                except (URLError, http.client.HTTPException, TimeoutError, OSError):
                    mtx_now = None
                if mtx_now is not None:
                    viewer_session_samples.append(mtx_now["viewer_sessions"])
                    probe_session_samples.append(mtx_now["probe_sessions"])
                    cdn_session_samples.append(mtx_now["cdn_sessions"])
                    ingest_online_all = ingest_online_all and mtx_now["ingest_online"]

        snaps_t1 = capture_snapshots_parallel(containers)
        origin_t1 = snaps_t1[origin_name]
        edge_t1 = snaps_t1.get(edge_name)
        ingest_end = poll_mediamtx_state(live_path, ingest_path)

        try:
            k6_rc = k6_proc.wait(timeout=graceful_stop_s + 20)
        except subprocess.TimeoutExpired:
            terminate_process(k6_proc)
            raise RuntimeError("k6 did not finish within bounded drain timeout")

        if k6_rc != 0:
            tail = _redact_secrets(k6_stderr_log.read_text(errors="ignore")[-500:].strip())
            raise RuntimeError(f"k6 exited with code {k6_rc}: {tail}")

        ffmpeg_alive = ff_proc.poll() is None
        origin_logs = read_container_logs(origin_name)
        origin_callback_logs = scan_origin_logs_for_callbacks(origin_logs)

        mediamtx_info = {
            "viewer_sessions_avg": round(statistics.mean(viewer_session_samples), 2),
            "viewer_sessions_max": max(viewer_session_samples),
            "probe_sessions_max": max(probe_session_samples),
            "cdn_sessions_max": max(cdn_session_samples),
        }
        ingest_info = {
            "online_start": ingest_start["ingest_online"],
            "online_end": ingest_end["ingest_online"],
            "online_sampled_all": bool(ingest_online_all),
            "online_throughout": bool(ingest_start["ingest_online"] and ingest_online_all and ingest_end["ingest_online"]),
            "bytes_delta": max(0, ingest_end["ingest_bytes"] - ingest_start["ingest_bytes"]),
            "ffmpeg_alive": ffmpeg_alive,
        }

        return assemble_run_result(
            mode=mode,
            vus=vus,
            warmup_s=warmup_s,
            duration_s=duration_s,
            window_start_epoch_ms=window_start_epoch_ms,
            window_end_epoch_ms=window_end_epoch_ms,
            k6_exited_before_t1=k6_exited_before_t1,
            origin_t0=origin_t0,
            origin_t1=origin_t1,
            origin_mem_samples=origin_mem_samples,
            origin_tcp_samples=origin_tcp_samples,
            edge_t0=edge_t0,
            edge_t1=edge_t1,
            edge_mem_samples=edge_mem_samples,
            edge_tcp_samples=edge_tcp_samples,
            mediamtx_info=mediamtx_info,
            ingest_info=ingest_info,
            hooks_cleared=hooks_cleared,
            origin_callback_logs=origin_callback_logs,
            legacy_probe_cleanup=legacy_probe_cleanup,
            summary_path=summary_file,
            max_clock_drift_ms=max_clock_drift_ms,
            max_snapshot_ms=max_snapshot_ms,
        )
    finally:
        terminate_process(k6_proc)
        terminate_process(ff_proc)
        if origin_created:
            subprocess.run(["docker", "rm", "-f", edge_name, origin_name], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        subprocess.run(["docker", "network", "rm", net_name], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)


def git_ref_info(repo_root: Path) -> tuple[str, str]:
    branch = subprocess.run(["git", "-C", str(repo_root), "rev-parse", "--abbrev-ref", "HEAD"], capture_output=True, text=True)
    commit = subprocess.run(["git", "-C", str(repo_root), "rev-parse", "--short", "HEAD"], capture_output=True, text=True)
    return (branch.stdout.strip() or "unknown", commit.stdout.strip() or "unknown")


def run_benchmark(args: argparse.Namespace) -> dict:
    vus_list = parse_vu_list(args.vus)
    modes = ["legacy", "edge"] if args.modes == "both" else [args.modes]
    server_image = ensure_prerequisites(modes, build_edge=not args.no_build)
    legacy_yml_text, legacy_source = resolve_legacy_mediamtx_config(REPO_ROOT)
    edge_yml_path = REPO_ROOT / "media-server/config/mediamtx.yml"
    git_branch, git_commit = git_ref_info(REPO_ROOT)

    with tempfile.TemporaryDirectory() as tmp:
        tmpdir = Path(tmp)
        state_dir = tmpdir / "keys"
        state_dir.mkdir(mode=0o700)
        fixture.openssl("genpkey", "-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:2048", "-out", state_dir / "private.pem")
        fixture.openssl("pkey", "-in", state_dir / "private.pem", "-pubout", "-out", state_dir / "public.pem")
        jwks_bytes = json.dumps(fixture.jwks(state_dir)).encode()

        legacy_yml_path = tmpdir / "mediamtx.legacy.yml"
        legacy_yml_path.write_text(legacy_yml_text)

        clip_path = tmpdir / "bench_clip.mp4"
        source_mbps = generate_benchmark_clip(
            clip_path,
            resolution=args.resolution,
            fps=args.fps,
            bitrate=args.bitrate,
            clip_seconds=args.clip_seconds,
        )

        phase_state: dict = {}
        phase_event = threading.Event()

        class BenchHandler(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                if self.path == "/stream/internal/api/media/jwks":
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(jwks_bytes)))
                    self.end_headers()
                    self.wfile.write(jwks_bytes)
                else:
                    self.send_response(404)
                    self.end_headers()

            def do_POST(self):
                length = int(self.headers.get("Content-Length", "0") or "0")
                raw = self.rfile.read(length) if length > 0 else b""
                if self.path == "/bench/start":
                    if raw:
                        phase_state.update(json.loads(raw.decode()))
                    phase_event.set()
                    self.send_response(200)
                    self.end_headers()
                else:
                    self.send_response(404)
                    self.end_headers()

            def log_message(self, *_args):
                pass

        server = http.server.ThreadingHTTPServer(("0.0.0.0", 0), BenchHandler)
        jwks_port = server.server_address[1]
        threading.Thread(target=server.serve_forever, daemon=True).start()

        runs: list[dict] = []
        try:
            for vu_count in vus_list:
                for mode in modes:
                    result = run_single_benchmark(
                        mode=mode,
                        vus=vu_count,
                        warmup_s=args.warmup,
                        duration_s=args.duration,
                        poll_interval_s=args.poll_interval,
                        max_clock_drift_ms=args.max_clock_drift_ms,
                        max_snapshot_ms=args.max_snapshot_ms,
                        origin_cpus=args.origin_cpus,
                        edge_cpus=args.edge_cpus,
                        server_image=server_image,
                        clip_path=clip_path,
                        state_dir=state_dir,
                        jwks_port=jwks_port,
                        phase_state=phase_state,
                        phase_event=phase_event,
                        legacy_yml_path=legacy_yml_path,
                        edge_yml_path=edge_yml_path,
                        tmpdir_path=tmpdir,
                    )
                    runs.append(result)
                    status_label = "PASS" if result["validity"]["valid"] else f"INVALID({','.join(result['validity']['reasons'])})"
                    print(
                        f"[{mode} | {vu_count} VUs] {status_label}: Origin TX={_fmt_num(result['origin']['tx_mbps'], ' Mbps')}, "
                        f"Viewer/CDN={result['mediamtx']['viewer_sessions_max']}/{result['mediamtx']['cdn_sessions_max']}, "
                        f"Errors={_fmt_num(result['k6']['error_rate_pct'], '%')}",
                        flush=True,
                    )
        finally:
            server.shutdown()
            server.server_close()

    report = {
        "meta": {
            "generated_at": datetime.now(timezone.utc).isoformat().replace("+00:00", "Z"),
            "git_branch": git_branch,
            "git_commit": git_commit,
            "legacy_config_source": legacy_source,
            "resolution": args.resolution,
            "fps": args.fps,
            "target_video_bitrate": args.bitrate,
            "source_bitrate_mbps": source_mbps,
            "clip_seconds": args.clip_seconds,
            "warmup_s": args.warmup,
            "duration_s": args.duration,
            "poll_interval_s": args.poll_interval,
            "max_clock_drift_ms": args.max_clock_drift_ms,
            "max_snapshot_ms": args.max_snapshot_ms,
            "origin_cpus": args.origin_cpus,
            "edge_cpus": args.edge_cpus,
            "vus_tiers": vus_list,
            "modes": modes,
        },
        "runs": runs,
        "comparisons": build_comparison_rows(runs),
    }

    out_dir = Path(args.output_dir)
    if not out_dir.is_absolute():
        out_dir = REPO_ROOT / out_dir
    out_dir.mkdir(parents=True, exist_ok=True)
    stamp = datetime.now(timezone.utc).strftime("%Y%m%d-%H%M%S")
    json_path = out_dir / f"benchmark-{stamp}.json"
    md_path = out_dir / f"benchmark-{stamp}.md"
    markdown = render_markdown_report(report)
    json_path.write_text(serialize_report_json(report))
    md_path.write_text(markdown + "\n")

    print("\n" + markdown, flush=True)
    print(f"Saved JSON report: {json_path}", flush=True)
    print(f"Saved Markdown report: {md_path}", flush=True)
    return report


def parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--modes", choices=("both", "legacy", "edge"), default="both")
    parser.add_argument("--vus", default="50,200", help="Comma-separated VU tiers (default: 50,200)")
    parser.add_argument("--warmup", type=int, default=10, help="Warm-up seconds before sampling (default: 10)")
    parser.add_argument("--duration", type=int, default=60, help="Steady-state measurement seconds (default: 60)")
    parser.add_argument("--poll-interval", type=float, default=1.0, help="Playlist poll interval seconds (default: 1.0)")
    parser.add_argument("--max-clock-drift-ms", type=float, default=DEFAULT_MAX_CLOCK_DRIFT_MS, help="Allowed container snapshot clock drift ms")
    parser.add_argument("--max-snapshot-ms", type=float, default=DEFAULT_MAX_SNAPSHOT_DURATION_MS, help="Allowed individual docker exec duration ms")
    parser.add_argument("--bitrate", default="2500k", help="FFmpeg target CBR video bitrate (default: 2500k)")
    parser.add_argument("--resolution", default="1280x720", help="FFmpeg synthetic video resolution (default: 1280x720)")
    parser.add_argument("--fps", type=int, default=30, help="FFmpeg frame rate (default: 30)")
    parser.add_argument("--clip-seconds", type=int, default=12, help="Looping source clip duration in seconds (default: 12)")
    parser.add_argument("--origin-cpus", type=float, default=None, help="Optional Docker --cpus cap for media-server")
    parser.add_argument("--edge-cpus", type=float, default=None, help="Optional Docker --cpus cap for media-edge")
    parser.add_argument("--no-build", action="store_true", help="Reuse existing reallive-media-edge:bench image")
    parser.add_argument("--output-dir", default=".local/streaming/benchmarks", help="Output directory for JSON/MD reports")
    args = parser.parse_args(argv)
    if (
        args.warmup < 0
        or args.duration <= 0
        or args.poll_interval <= 0
        or args.fps <= 0
        or args.clip_seconds < 4
        or args.max_clock_drift_ms <= 0
        or args.max_snapshot_ms <= 0
    ):
        parser.error("Invalid numeric timing/media option")
    return args


def main(argv: list[str] | None = None) -> int:
    args = parse_args(argv)
    run_benchmark(args)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
