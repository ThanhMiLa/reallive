import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import Hls, { FetchLoader } from 'hls.js'
import { isAxiosError } from 'axios'
import { streamApi } from '@/api/stream.api'
import type { StreamMetadata } from '@/types/stream.types'
import { StreamControls } from './StreamControls'
import { useSessionElapsed } from './useSessionElapsed'
import type { SessionClock } from './useSessionElapsed'

interface Props {
  sessionId: string
  sessionClock: SessionClock
  refreshMetadata: () => Promise<StreamMetadata | null>
  mode?: 'preview' | 'viewer'
  onAccessError?: (error: unknown) => void
}

const mediaBase = import.meta.env.VITE_STREAM_HLS_BASE_URL || 'http://localhost:8898'

const MIN_REFRESH_DELAY_MS = 5_000
const MAX_REFRESH_LEAD_MS = 60_000
const MIN_REFRESH_LEAD_MS = 15_000
const MAX_REFRESH_JITTER_MS = 15_000
const TRANSIENT_REFRESH_RETRY_MS = 5_000
const REACTIVE_RENEW_COOLDOWN_MS = 10_000

function estimateServerNowMs(clock: SessionClock): number {
  const serverMs = Date.parse(clock.serverTime)
  if (Number.isFinite(serverMs) && Number.isFinite(clock.receivedAt) && clock.receivedAt > 0) {
    return serverMs + Math.max(0, Date.now() - clock.receivedAt)
  }
  return Date.now()
}

function parseMediaBase(raw: string): URL | null {
  try {
    const parsed = new URL(raw)
    if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return null
    return parsed
  } catch {
    return null
  }
}

function computeRefreshDelayMs(readExpiresAt: string | undefined, clock: SessionClock): number | null {
  if (!readExpiresAt) return null
  const expiresMs = Date.parse(readExpiresAt)
  if (!Number.isFinite(expiresMs)) return null
  const remainingMs = expiresMs - estimateServerNowMs(clock)
  if (!Number.isFinite(remainingMs) || remainingMs <= MIN_REFRESH_DELAY_MS) {
    return null
  }
  const leadMs = Math.min(
    MAX_REFRESH_LEAD_MS,
    Math.max(MIN_REFRESH_LEAD_MS, Math.floor(remainingMs * 0.2)),
  )
  const maxJitterMs = Math.min(
    MAX_REFRESH_JITTER_MS,
    Math.max(0, remainingMs - leadMs - MIN_REFRESH_DELAY_MS),
  )
  const jitterMs = maxJitterMs > 0 ? Math.floor(Math.random() * maxJitterMs) : 0
  return Math.max(MIN_REFRESH_DELAY_MS, remainingMs - leadMs - jitterMs)
}

const COPY = {
  preview: {
    ariaLabel: 'Stream preview',
    opening: 'Opening preview…',
    retry: 'Retry preview',
    unsupported: 'Preview is not supported in this browser. Try Chrome or Edge on desktop.',
    mismatch: 'The preview URL does not match the configured media server.',
    pressPlay: 'Press play to start the preview.',
    decodeError: 'The preview cannot decode this video.',
    unavailable: 'Preview unavailable. Check your connection and try again.',
    openFailed: 'Could not open the preview. Check your connection and try again.',
  },
  viewer: {
    ariaLabel: 'Live stream player',
    opening: 'Loading live stream…',
    retry: 'Retry stream',
    unsupported:
      'Live stream playback is not supported in this browser. Try Chrome or Edge on desktop.',
    mismatch: 'The stream URL does not match the configured media server.',
    pressPlay: 'Press play to watch the live stream.',
    decodeError: 'The player cannot decode this video.',
    unavailable: 'Stream playback unavailable. Check your connection and try again.',
    openFailed: 'Could not open the live stream. Check your connection and try again.',
  },
} as const

export function StreamPlayer({
  sessionId,
  sessionClock,
  refreshMetadata,
  mode = 'preview',
  onAccessError,
}: Props) {
  const elapsed = useSessionElapsed(sessionClock)
  const duration = elapsed == null ? '--:--:--' : [Math.floor(elapsed / 3600), Math.floor(elapsed / 60) % 60, Math.floor(elapsed) % 60].map((part) => String(part).padStart(2, '0')).join(':')
  const copy = COPY[mode]
  const videoRef = useRef<HTMLVideoElement>(null)
  const containerRef = useRef<HTMLDivElement>(null)
  const hlsRef = useRef<Hls | null>(null)
  const [activeHls, setActiveHls] = useState<Hls | null>(null)
  const [notice, setNotice] = useState('')
  useEffect(() => {
    if (!notice) return
    const timer = setTimeout(() => setNotice(''), 4000)
    return () => clearTimeout(timer)
  }, [notice])
  const clockRef = useRef(sessionClock)
  const refreshRef = useRef(refreshMetadata)
  const onAccessErrorRef = useRef(onAccessError)
  useLayoutEffect(() => {
    clockRef.current = sessionClock
    refreshRef.current = refreshMetadata
    onAccessErrorRef.current = onAccessError
  }, [sessionClock, refreshMetadata, onAccessError])
  const [attempt, setAttempt] = useState(0)
  const [message, setMessage] = useState<string>(copy.opening)
  const [failed, setFailed] = useState(false)

  useEffect(() => {
    const video = videoRef.current
    if (!video) return
    video.volume = 1
    video.muted = false
  }, [sessionId])

  useEffect(() => {
    const video = videoRef.current
    if (!video) return
    const abort = new AbortController()
    let alive = true
    let hls: Hls | undefined
    let generation = 0
    let readToken = ''
    let readExpiresAt: string | undefined
    let refreshDueAtMs: number | undefined
    let renewed = false
    let lastReactiveRenewAt = -REACTIVE_RENEW_COOLDOWN_MS
    let decodeRecovered = false
    let mediaRetries = 0
    let recoveryTimer: ReturnType<typeof setTimeout> | undefined
    let refreshTimer: ReturnType<typeof setTimeout> | undefined
    let refreshAbort: AbortController | null = null
    let refreshBlocked = false

    const clearRefreshState = () => {
      if (refreshTimer) {
        clearTimeout(refreshTimer)
        refreshTimer = undefined
      }
      if (refreshAbort) {
        refreshAbort.abort()
        refreshAbort = null
      }
      refreshDueAtMs = undefined
    }

    const teardownPlayer = (instance?: Hls) => {
      clearRefreshState()
      readExpiresAt = undefined
      const target = instance ?? hls
      if (target) {
        target.destroy()
      }
      if (!instance || hls === instance) {
        hls = undefined
        hlsRef.current = null
        setActiveHls(null)
      }
    }

    const base = parseMediaBase(mediaBase)
    const prefix = `/live/${encodeURIComponent(sessionId)}/`

    const isValidPlaybackUrl = (rawUrl: string): URL | null => {
      if (!base) return null
      try {
        const parsed = new URL(rawUrl)
        if (
          parsed.origin !== base.origin ||
          parsed.pathname !== `${prefix}index.m3u8` ||
          parsed.search ||
          parsed.hash ||
          parsed.username ||
          parsed.password
        ) {
          return null
        }
        return parsed
      } catch {
        return null
      }
    }

    const scheduleSilentRefresh = (
      expiresAt: string | undefined,
      activeGen: number,
      retriedTransient = false,
    ) => {
      if (refreshTimer) {
        clearTimeout(refreshTimer)
        refreshTimer = undefined
      }
      if (!alive || activeGen !== generation || refreshBlocked || !hls) return
      const delayMs = computeRefreshDelayMs(expiresAt, clockRef.current)
      if (delayMs == null) {
        refreshDueAtMs = undefined
        return
      }
      refreshDueAtMs = estimateServerNowMs(clockRef.current) + delayMs
      refreshTimer = setTimeout(() => {
        refreshTimer = undefined
        void runSilentRefresh(activeGen, expiresAt, retriedTransient)
      }, delayMs)
    }

    const runSilentRefresh = async (
      activeGen: number,
      currentExpiresAt: string | undefined,
      retriedTransient: boolean,
    ) => {
      if (!alive || activeGen !== generation || refreshAbort || refreshBlocked || !hls) return
      const controller = new AbortController()
      refreshAbort = controller
      try {
        const next = await streamApi.access(sessionId, controller.signal)
        if (!alive || activeGen !== generation || !hls || next.sessionId !== sessionId) return
        if (!isValidPlaybackUrl(next.playbackUrl)) return
        readToken = next.readToken
        readExpiresAt = next.readExpiresAt
        scheduleSilentRefresh(next.readExpiresAt, activeGen, false)
      } catch (error) {
        if (!alive || controller.signal.aborted || activeGen !== generation || !hls) return
        if (isAxiosError(error)) {
          const status = error.response?.status
          if (status === 401 || status === 403) {
            refreshBlocked = true
            clearRefreshState()
            onAccessErrorRef.current?.(error)
            return
          }
          if (status === 409) {
            if (refreshTimer) {
              clearTimeout(refreshTimer)
              refreshTimer = undefined
            }
            refreshDueAtMs = undefined
            const latest = await refreshRef.current().catch(() => null)
            if (!alive || controller.signal.aborted || activeGen !== generation || !hls) return
            if (latest && latest.status !== 'LIVE') {
              refreshBlocked = true
              clearRefreshState()
              return
            }
            if (!retriedTransient && currentExpiresAt) {
              const remainingMs = Date.parse(currentExpiresAt) - estimateServerNowMs(clockRef.current)
              const retryDelayMs =
                Number.isFinite(remainingMs) && remainingMs > TRANSIENT_REFRESH_RETRY_MS + 1_000
                  ? TRANSIENT_REFRESH_RETRY_MS
                  : 1_000
              if (!Number.isFinite(remainingMs) || remainingMs > 1_000) {
                refreshDueAtMs = estimateServerNowMs(clockRef.current) + retryDelayMs
                refreshTimer = setTimeout(() => {
                  refreshTimer = undefined
                  void runSilentRefresh(activeGen, currentExpiresAt, true)
                }, retryDelayMs)
              }
            }
            return
          }
        }
        if (!retriedTransient && currentExpiresAt) {
          const remainingMs = Date.parse(currentExpiresAt) - estimateServerNowMs(clockRef.current)
          if (Number.isFinite(remainingMs) && remainingMs > TRANSIENT_REFRESH_RETRY_MS + 1_000) {
            if (refreshTimer) clearTimeout(refreshTimer)
            refreshDueAtMs = estimateServerNowMs(clockRef.current) + TRANSIENT_REFRESH_RETRY_MS
            refreshTimer = setTimeout(() => {
              refreshTimer = undefined
              void runSilentRefresh(activeGen, currentExpiresAt, true)
            }, TRANSIENT_REFRESH_RETRY_MS)
          }
        }
      } finally {
        if (refreshAbort === controller) {
          refreshAbort = null
        }
      }
    }

    const handleVisibilityChange = () => {
      if (
        !alive ||
        document.visibilityState !== 'visible' ||
        !hls ||
        !readExpiresAt ||
        refreshAbort ||
        refreshBlocked
      ) {
        return
      }
      const nowMs = estimateServerNowMs(clockRef.current)
      const expiresMs = Date.parse(readExpiresAt)
      const isDueOrExpired =
        (refreshDueAtMs != null && nowMs >= refreshDueAtMs) ||
        (Number.isFinite(expiresMs) && nowMs >= expiresMs)
      if (isDueOrExpired) {
        if (refreshTimer) {
          clearTimeout(refreshTimer)
          refreshTimer = undefined
        }
        void runSilentRefresh(generation, readExpiresAt, false)
      }
    }
    document.addEventListener('visibilitychange', handleVisibilityChange)

    const retryMedia = () => {
      if (mediaRetries >= 3 || recoveryTimer) return false
      mediaRetries += 1
      recoveryTimer = setTimeout(() => {
        recoveryTimer = undefined
        if (alive) void open(true)
      }, 1000 * mediaRetries)
      return true
    }

    const fail = (text: string) => {
      if (alive) {
        setMessage(text)
        setFailed(true)
      }
    }

    const open = async (checkStatus: boolean) => {
      const activeGen = ++generation
      clearRefreshState()
      refreshBlocked = false
      try {
        if (!Hls.isSupported()) {
          fail(copy.unsupported)
          return
        }
        if (!base) {
          fail(copy.mismatch)
          return
        }
        if (checkStatus) {
          const latest = await refreshRef.current()
          if (!alive || activeGen !== generation) return
          if (!latest) {
            fail('Could not refresh stream status. Check your connection and try again.')
            return
          }
          if (latest.status !== 'LIVE') {
            if (latest.status === 'RECONNECTING') retryMedia()
            return
          }
        }
        const access = await streamApi.access(sessionId, abort.signal)
        if (!alive || activeGen !== generation || access.sessionId !== sessionId) return
        const manifest = isValidPlaybackUrl(access.playbackUrl)
        if (!manifest) {
          fail(copy.mismatch)
          return
        }
        readToken = access.readToken
        readExpiresAt = access.readExpiresAt
        teardownPlayer()
        readExpiresAt = access.readExpiresAt
        const retry = {
          maxNumRetry: 2,
          retryDelayMs: 1000,
          maxRetryDelayMs: 4000,
          backoff: 'exponential' as const,
        }
        const policy = {
          maxTimeToFirstByteMs: 10000,
          maxLoadTimeMs: 20000,
          timeoutRetry: retry,
          errorRetry: retry,
        }
        const instance = new Hls({
          loader: FetchLoader,
          lowLatencyMode: false,
          liveSyncDuration: 1,
          liveMaxLatencyDuration: 4,
          manifestLoadPolicy: { default: policy },
          playlistLoadPolicy: { default: policy },
          fragLoadPolicy: { default: policy },
          fetchSetup: async (context, init) => {
            const target = new URL(context.url, manifest)
            if (
              target.origin !== base.origin ||
              !target.pathname.startsWith(prefix) ||
              /%2f|%5c/i.test(target.pathname) ||
              target.username ||
              target.password
            ) {
              throw new Error('Media request outside the stream path')
            }
            if (!readToken) {
              throw new Error('Missing playback token')
            }
            const headers = new Headers(init.headers)
            headers.set('Authorization', `Bearer ${readToken}`)
            return new Request(target, { ...init, headers, credentials: 'omit', redirect: 'error' })
          },
        })
        hls = instance
        hlsRef.current = instance
        setActiveHls(instance)
        scheduleSilentRefresh(access.readExpiresAt, activeGen, false)
        instance.on(Hls.Events.MANIFEST_PARSED, () => {
          if (!alive || activeGen !== generation) return
          renewed = false
          setFailed(false)
          setMessage('')
          void video.play().catch(async (error: unknown) => {
            if (!alive || activeGen !== generation) return
            if (error instanceof DOMException && error.name === 'NotAllowedError') {
              video.muted = true
              try {
                await video.play()
                if (alive && activeGen === generation) {
                  setNotice('Playback started muted. Turn on sound when ready.')
                }
                return
              } catch {
                // Some browsers also block muted autoplay.
              }
            }
            if (alive && activeGen === generation) setMessage(copy.pressPlay)
          })
        })
        instance.on(Hls.Events.ERROR, (_event, data) => {
          if (!alive || activeGen !== generation || !data.fatal) return
          const status = data.response?.code
          if (status === 401 || status === 403) {
            const nowPerf = performance.now()
            const canReactiveRenew =
              !renewed &&
              !refreshBlocked &&
              nowPerf - lastReactiveRenewAt >= REACTIVE_RENEW_COOLDOWN_MS
            teardownPlayer(instance)
            if (canReactiveRenew) {
              renewed = true
              lastReactiveRenewAt = nowPerf
              void open(true)
            } else {
              fail(copy.unavailable)
            }
          } else if (data.type === Hls.ErrorTypes.MEDIA_ERROR && !decodeRecovered) {
            decodeRecovered = true
            instance.recoverMediaError()
          } else if ((data.type === Hls.ErrorTypes.NETWORK_ERROR || status === 404 || status === 503) && retryMedia()) {
            teardownPlayer(instance)
            setMessage('Reconnecting to the stream…')
          } else {
            teardownPlayer(instance)
            fail(
              data.type === Hls.ErrorTypes.MEDIA_ERROR
                ? copy.decodeError
                : copy.unavailable,
            )
          }
        })
        instance.loadSource(manifest.href)
        instance.attachMedia(video)
      } catch (error) {
        if (!alive || abort.signal.aborted || activeGen !== generation) return
        clearRefreshState()
        onAccessErrorRef.current?.(error)
        if (isAxiosError(error) && error.response?.status === 409) {
          await refreshRef.current().catch(() => null)
          fail('Stream status changed. Waiting for an update.')
        } else {
          fail(copy.openFailed)
        }
      }
    }
    void open(attempt > 0)
    return () => {
      alive = false
      generation += 1
      document.removeEventListener('visibilitychange', handleVisibilityChange)
      if (recoveryTimer) clearTimeout(recoveryTimer)
      abort.abort()
      teardownPlayer()
      video.removeAttribute('src')
      video.load()
    }
  }, [sessionId, attempt, copy])

  return (
    <div ref={containerRef} className="relative aspect-video bg-black">
      <video
        ref={videoRef}
        className="h-full w-full"
        playsInline
        aria-label={copy.ariaLabel}
        onPlay={() => {
          if (!failed && message === copy.pressPlay) {
            setMessage('')
          }
        }}
      />
      <StreamControls videoRef={videoRef} containerRef={containerRef} hls={activeHls} failed={failed} onNotice={setNotice} duration={duration} />
      {notice && <div role="status" className="absolute left-4 top-4 rounded bg-black/85 p-3 text-sm text-white">{notice}</div>}
      {message && (
        <div
          role="status"
          className="absolute inset-x-4 bottom-16 rounded-lg bg-black/85 p-3 text-center text-sm text-gray-200"
        >
          {message}
          {failed && (
            <button
              type="button"
              className="ml-3 text-[#ff5366] underline focus-visible:outline-2"
              onClick={() => {
                setFailed(false)
                setMessage(copy.opening)
                setAttempt((value) => value + 1)
              }}
            >
              {copy.retry}
            </button>
          )}
        </div>
      )}
    </div>
  )
}
