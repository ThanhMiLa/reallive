import http from 'k6/http';
import exec from 'k6/execution';
import { sleep } from 'k6';
import { SharedArray } from 'k6/data';
import { Counter, Gauge, Trend } from 'k6/metrics';

const MASTER_URL = __ENV.MASTER_URL;
const ORIGIN_HEADER = __ENV.ORIGIN_HEADER || 'http://localhost:5173';
const VUS = Number(__ENV.VUS || '50');
const WARMUP_MS = Number(__ENV.WARMUP_MS || '10000');
const STEADY_MS = Number(__ENV.STEADY_MS || '60000');
const POST_KEEPALIVE_MS = Number(__ENV.POST_KEEPALIVE_MS || '1500');
const GRACEFUL_STOP_S = Number(__ENV.GRACEFUL_STOP_S || '12');
const POLL_INTERVAL_S = Number(__ENV.POLL_INTERVAL_S || '1.0');
const SUMMARY_FILE = __ENV.SUMMARY_FILE || '';
const PHASE_URL = __ENV.PHASE_URL || '';

const SCENARIO_DURATION_MS =
  Number(__ENV.SCENARIO_DURATION_MS || '0') ||
  WARMUP_MS + STEADY_MS + POST_KEEPALIVE_MS;

const TOKENS = new SharedArray('tokens', () =>
  JSON.parse(open(__ENV.TOKENS_FILE)),
);

const benchSetupDoneMs = new Gauge('bench_setup_done_ms');
const benchScenarioStartMs = new Gauge('bench_scenario_start_ms');
const benchWindowStartMs = new Gauge('bench_window_start_ms');
const benchWindowEndMs = new Gauge('bench_window_end_ms');
const benchTeardownMs = new Gauge('bench_teardown_ms');

const steadyActiveVus = new Counter('steady_active_vus');
const steadyReqs = new Counter('steady_reqs');
const steadyPlaylistReqs = new Counter('steady_playlist_reqs');
const steadySegmentReqs = new Counter('steady_segment_reqs');
const steadyErrors = new Counter('steady_errors');
const steadyPlErrors = new Counter('steady_pl_errors');
const steadySegErrors = new Counter('steady_seg_errors');
const steadyNetworkErrors = new Counter('steady_network_errors');
const steadyPlNetworkErrors = new Counter('steady_pl_network_errors');
const steadySegNetworkErrors = new Counter('steady_seg_network_errors');

const steadyClientPayloadBytes = new Counter('steady_client_payload_bytes');
const steadySegmentPayloadBytes = new Counter('steady_segment_payload_bytes');
const steadyPayloadByteGaps = new Counter('steady_payload_byte_gaps');

const steadyPlaylistMs = new Trend('steady_playlist_ms', true);
const steadySegmentMs = new Trend('steady_segment_ms', true);

const steadyCacheHit = new Counter('steady_cache_hit');
const steadyCacheStale = new Counter('steady_cache_stale_or_updating');
const steadyCacheMissExpired = new Counter('steady_cache_miss_or_expired');
const steadyCacheBypass = new Counter('steady_cache_bypass_or_revalidated');
const steadyCacheNoHeader = new Counter('steady_cache_no_header');
const steadyCacheUnknown = new Counter('steady_cache_unknown');

const steadyPlCacheHit = new Counter('steady_pl_cache_hit');
const steadyPlCacheStale = new Counter('steady_pl_cache_stale_or_updating');
const steadyPlCacheMissExpired = new Counter('steady_pl_cache_miss_or_expired');
const steadyPlCacheBypass = new Counter('steady_pl_cache_bypass_or_revalidated');
const steadyPlCacheNoHeader = new Counter('steady_pl_cache_no_header');
const steadyPlCacheUnknown = new Counter('steady_pl_cache_unknown');

const steadySegCacheHit = new Counter('steady_seg_cache_hit');
const steadySegCacheStale = new Counter('steady_seg_cache_stale_or_updating');
const steadySegCacheMissExpired = new Counter('steady_seg_cache_miss_or_expired');
const steadySegCacheBypass = new Counter('steady_seg_cache_bypass_or_revalidated');
const steadySegCacheNoHeader = new Counter('steady_seg_cache_no_header');
const steadySegCacheUnknown = new Counter('steady_seg_cache_unknown');

export const options = {
  scenarios: {
    viewers: {
      executor: 'constant-vus',
      vus: VUS,
      duration: `${SCENARIO_DURATION_MS}ms`,
      gracefulStop: `${GRACEFUL_STOP_S}s`,
    },
  },
  summaryTrendStats: ['avg', 'min', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'],
  // Default to discarding unneeded bodies (e.g. 302 redirects/errors) while requesting explicit text/binary when needed.
  discardResponseBodies: true,
  // Preserve per-VU MediaMTX HLS session cookies across iterations just like a browser tab.
  noCookiesReset: true,
};

const SEEN_CAP = 128;
let vuState = null;
let vuScenarioRecorded = false;
let vuSteadyActiveRecorded = false;

function getHeader(headers, targetLower) {
  if (!headers) {
    return '';
  }
  if (headers[targetLower] !== undefined) {
    return String(headers[targetLower]);
  }
  const keys = Object.keys(headers);
  for (let i = 0; i < keys.length; i++) {
    if (keys[i].toLowerCase() === targetLower) {
      return String(headers[keys[i]]);
    }
  }
  return '';
}

function stripQuery(url) {
  const hashIdx = url.indexOf('#');
  const noHash = hashIdx >= 0 ? url.slice(0, hashIdx) : url;
  const qIdx = noHash.indexOf('?');
  return qIdx >= 0 ? noHash.slice(0, qIdx) : noHash;
}

function resolveUrl(baseUrl, ref) {
  if (!ref) {
    return baseUrl;
  }
  if (ref.startsWith('http://') || ref.startsWith('https://')) {
    return ref;
  }
  const schemeIdx = baseUrl.indexOf('://');
  if (schemeIdx < 0) {
    return ref;
  }
  const pathStart = baseUrl.indexOf('/', schemeIdx + 3);
  const origin = pathStart >= 0 ? baseUrl.slice(0, pathStart) : baseUrl;
  const basePathWithQuery = pathStart >= 0 ? baseUrl.slice(pathStart) : '/';
  const basePath = stripQuery(basePathWithQuery);

  let refPath = ref;
  let refQuery = '';
  const refHashIdx = refPath.indexOf('#');
  if (refHashIdx >= 0) {
    refPath = refPath.slice(0, refHashIdx);
  }
  const refQIdx = refPath.indexOf('?');
  if (refQIdx >= 0) {
    refQuery = refPath.slice(refQIdx);
    refPath = refPath.slice(0, refQIdx);
  }

  let combined;
  if (refPath.startsWith('/')) {
    combined = refPath;
  } else {
    const slashIdx = basePath.lastIndexOf('/');
    const baseDir = slashIdx >= 0 ? basePath.slice(0, slashIdx + 1) : '/';
    combined = baseDir + refPath;
  }

  const stack = [];
  const parts = combined.split('/');
  for (let i = 0; i < parts.length; i++) {
    const part = parts[i];
    if (part === '' || part === '.') {
      continue;
    }
    if (part === '..') {
      if (stack.length > 0) {
        stack.pop();
      }
      continue;
    }
    stack.push(part);
  }

  return `${origin}/${stack.join('/')}${refQuery}`;
}

function parseMasterVariants(masterText) {
  const variants = [];
  const seen = new Set();
  const lines = masterText.split(/\r?\n/);

  for (let i = 0; i < lines.length; i++) {
    const line = lines[i].trim();
    if (!line) {
      continue;
    }
    if (!line.startsWith('#')) {
      if (!seen.has(line)) {
        seen.add(line);
        variants.push(line);
      }
      continue;
    }
    if (line.startsWith('#EXT-X-MEDIA:')) {
      const match = /URI="([^"]+)"/.exec(line);
      if (match && !seen.has(match[1])) {
        seen.add(match[1]);
        variants.push(match[1]);
      }
    }
  }
  return variants;
}

function parseMediaPlaylist(plText) {
  let initUri = null;
  const segments = [];
  const lines = plText.split(/\r?\n/);

  for (let i = 0; i < lines.length; i++) {
    const line = lines[i].trim();
    if (!line) {
      continue;
    }
    if (line.startsWith('#EXT-X-MAP:')) {
      const match = /URI="([^"]+)"/.exec(line);
      if (match) {
        initUri = match[1];
      }
      continue;
    }
    if (!line.startsWith('#')) {
      segments.push(line);
    }
  }
  return { initUri, segments };
}

function utf8ByteLength(str) {
  let bytes = 0;
  for (let i = 0; i < str.length; i++) {
    const code = str.charCodeAt(i);
    if (code < 0x80) {
      bytes += 1;
    } else if (code < 0x800) {
      bytes += 2;
    } else if (code >= 0xd800 && code <= 0xdbff) {
      bytes += 4;
      i += 1;
    } else {
      bytes += 3;
    }
  }
  return bytes;
}

function readPayloadBytes(res) {
  if (res.body !== null && res.body !== undefined) {
    if (typeof res.body === 'string') {
      return { ok: true, bytes: utf8ByteLength(res.body) };
    }
    if (typeof res.body.byteLength === 'number') {
      return { ok: true, bytes: res.body.byteLength };
    }
  }
  const clHeader = getHeader(res.headers, 'content-length');
  if (clHeader !== '') {
    const cl = Number(clHeader);
    if (Number.isFinite(cl) && cl >= 0) {
      return { ok: true, bytes: cl };
    }
  }
  return { ok: false, bytes: 0 };
}

function classifyCacheHeader(rawHeader, kind) {
  const status = rawHeader.trim().toUpperCase();
  const isPlaylist = kind === 'playlist';

  if (!status) {
    steadyCacheNoHeader.add(1);
    (isPlaylist ? steadyPlCacheNoHeader : steadySegCacheNoHeader).add(1);
    return;
  }
  if (status === 'HIT') {
    steadyCacheHit.add(1);
    (isPlaylist ? steadyPlCacheHit : steadySegCacheHit).add(1);
    return;
  }
  if (status === 'STALE' || status === 'UPDATING') {
    steadyCacheStale.add(1);
    (isPlaylist ? steadyPlCacheStale : steadySegCacheStale).add(1);
    return;
  }
  if (status === 'MISS' || status === 'EXPIRED') {
    steadyCacheMissExpired.add(1);
    (isPlaylist ? steadyPlCacheMissExpired : steadySegCacheMissExpired).add(1);
    return;
  }
  if (status === 'BYPASS' || status === 'REVALIDATED') {
    steadyCacheBypass.add(1);
    (isPlaylist ? steadyPlCacheBypass : steadySegCacheBypass).add(1);
    return;
  }
  steadyCacheUnknown.add(1);
  (isPlaylist ? steadyPlCacheUnknown : steadySegCacheUnknown).add(1);
}

function recordMetric(res, kind, inSteadyCohort) {
  if (!inSteadyCohort) {
    return;
  }
  steadyReqs.add(1);
  if (kind === 'playlist') {
    steadyPlaylistReqs.add(1);
  } else {
    steadySegmentReqs.add(1);
  }

  if (res.status === 0) {
    steadyErrors.add(1);
    steadyNetworkErrors.add(1);
    if (kind === 'playlist') {
      steadyPlErrors.add(1);
      steadyPlNetworkErrors.add(1);
    } else {
      steadySegErrors.add(1);
      steadySegNetworkErrors.add(1);
    }
    return;
  }

  // Classify X-Cache-Status for all HTTP responses (including 4xx/5xx upstream failures).
  classifyCacheHeader(getHeader(res.headers, 'x-cache-status'), kind);

  if (res.status !== 200) {
    steadyErrors.add(1);
    if (kind === 'playlist') {
      steadyPlErrors.add(1);
    } else {
      steadySegErrors.add(1);
    }
    return;
  }

  steadyErrors.add(0);
  if (kind === 'playlist') {
    steadyPlaylistMs.add(res.timings.duration);
  } else {
    steadySegmentMs.add(res.timings.duration);
  }

  const byteInfo = readPayloadBytes(res);
  if (!byteInfo.ok) {
    steadyPayloadByteGaps.add(1);
  } else {
    steadyClientPayloadBytes.add(byteInfo.bytes);
    if (kind === 'segment') {
      steadySegmentPayloadBytes.add(byteInfo.bytes);
    }
  }
}

function trackedGet(url, reqHeaders, responseType, timeout, kind, data) {
  // Steady cohort membership is fixed strictly at request start, never after completion.
  const reqStartMs = Date.now();
  const inSteadyCohort =
    reqStartMs >= data.windowStartMs && reqStartMs < data.windowEndMs;
  if (inSteadyCohort && !vuSteadyActiveRecorded) {
    vuSteadyActiveRecorded = true;
    steadyActiveVus.add(1);
  }
  const res = http.get(url, {
    headers: reqHeaders,
    responseType,
    timeout,
  });
  recordMetric(res, kind, inSteadyCohort);
  return res;
}

function markSeen(state, key) {
  if (state.seen.has(key)) {
    return;
  }
  state.seen.add(key);
  state.seenOrder.push(key);
  if (state.seenOrder.length > SEEN_CAP) {
    const oldest = state.seenOrder.shift();
    state.seen.delete(oldest);
  }
}

function joinStream(token, data) {
  const reqHeaders = {
    Authorization: `Bearer ${token}`,
    Origin: ORIGIN_HEADER,
  };
  const masterRes = trackedGet(
    MASTER_URL,
    reqHeaders,
    'text',
    '8s',
    'playlist',
    data,
  );
  if (masterRes.status !== 200 || !masterRes.body) {
    return null;
  }

  const effectiveMasterUrl = masterRes.url || MASTER_URL;
  const variants = parseMasterVariants(String(masterRes.body));
  if (variants.length === 0) {
    return null;
  }

  const state = {
    token,
    renditions: [],
    seen: new Set(),
    seenOrder: [],
  };

  for (let i = 0; i < variants.length; i++) {
    const plUrl = resolveUrl(effectiveMasterUrl, variants[i]);
    const plRes = trackedGet(
      plUrl,
      reqHeaders,
      'text',
      '8s',
      'playlist',
      data,
    );
    if (plRes.status !== 200 || !plRes.body) {
      return null;
    }

    const resolvedPlUrl = plRes.url || plUrl;
    const parsed = parseMediaPlaylist(String(plRes.body));
    state.renditions.push({ url: resolvedPlUrl });

    if (parsed.initUri) {
      const initUrl = resolveUrl(resolvedPlUrl, parsed.initUri);
      const initKey = stripQuery(initUrl);
      if (!state.seen.has(initKey)) {
        const initRes = trackedGet(
          initUrl,
          reqHeaders,
          'binary',
          '10s',
          'segment',
          data,
        );
        if (initRes.status === 200) {
          markSeen(state, initKey);
        }
      }
    }

    // Seed older segments as seen and fetch the newest live segment on join.
    for (let s = 0; s < parsed.segments.length; s++) {
      const segUrl = resolveUrl(resolvedPlUrl, parsed.segments[s]);
      const segKey = stripQuery(segUrl);
      if (s < parsed.segments.length - 1) {
        markSeen(state, segKey);
      } else if (!state.seen.has(segKey)) {
        const segRes = trackedGet(
          segUrl,
          reqHeaders,
          'binary',
          '10s',
          'segment',
          data,
        );
        if (segRes.status === 200) {
          markSeen(state, segKey);
        }
      }
    }
  }

  return state;
}

export function setup() {
  const setupDoneMs = Date.now();
  const windowStartMs = setupDoneMs + WARMUP_MS;
  const windowEndMs = windowStartMs + STEADY_MS;

  benchSetupDoneMs.add(setupDoneMs);
  benchWindowStartMs.add(windowStartMs);
  benchWindowEndMs.add(windowEndMs);

  if (PHASE_URL) {
    http.post(
      PHASE_URL,
      JSON.stringify({
        event: 'k6_setup_done',
        setupDoneMs,
        windowStartMs,
        windowEndMs,
      }),
      { headers: { 'Content-Type': 'application/json' }, timeout: '5s' },
    );
  }
  return { setupDoneMs, windowStartMs, windowEndMs };
}

export default function (data) {
  if (!vuScenarioRecorded) {
    vuScenarioRecorded = true;
    benchScenarioStartMs.add(exec.scenario.startTime);
  }

  const iterStart = Date.now();
  const token = TOKENS[(__VU - 1) % TOKENS.length];

  if (vuState === null) {
    sleep(Math.random() * POLL_INTERVAL_S);
    vuState = joinStream(token, data);
    if (vuState === null) {
      sleep(0.5);
    }
    return;
  }

  const reqHeaders = {
    Authorization: `Bearer ${vuState.token}`,
    Origin: ORIGIN_HEADER,
  };

  for (let i = 0; i < vuState.renditions.length; i++) {
    const rendition = vuState.renditions[i];
    const plRes = trackedGet(
      rendition.url,
      reqHeaders,
      'text',
      '8s',
      'playlist',
      data,
    );

    if (plRes.status !== 200 || !plRes.body) {
      if (plRes.status === 401 || plRes.status === 403 || plRes.status === 404) {
        vuState = null;
        break;
      }
      continue;
    }

    if (plRes.url) {
      rendition.url = plRes.url;
    }

    const parsed = parseMediaPlaylist(String(plRes.body));
    for (let s = 0; s < parsed.segments.length; s++) {
      const segUrl = resolveUrl(rendition.url, parsed.segments[s]);
      const segKey = stripQuery(segUrl);
      if (vuState.seen.has(segKey)) {
        continue;
      }
      const segRes = trackedGet(
        segUrl,
        reqHeaders,
        'binary',
        '10s',
        'segment',
        data,
      );
      if (segRes.status === 200) {
        markSeen(vuState, segKey);
      }
    }
  }

  const elapsedS = (Date.now() - iterStart) / 1000;
  if (elapsedS < POLL_INTERVAL_S) {
    sleep(POLL_INTERVAL_S - elapsedS);
  }
}

export function teardown() {
  benchTeardownMs.add(Date.now());
}

export function handleSummary(data) {
  const out = {};
  if (SUMMARY_FILE) {
    out[SUMMARY_FILE] = JSON.stringify(data, null, 2);
  }
  const reqCount = data.metrics.steady_reqs ? data.metrics.steady_reqs.values.count : 0;
  out.stdout = `k6 steady_reqs=${reqCount}\n`;
  return out;
}
