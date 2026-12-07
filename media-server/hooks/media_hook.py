#!/usr/bin/env python3
"""Publish MediaMTX ingest source events to Kafka with bounded retries."""

from datetime import datetime, timezone
import json
import os
import re
import signal
import sys
import time
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler
from uuid import UUID, uuid4


REQUEST_TIMEOUT = 2
TOTAL_TIMEOUT = 10
MAX_ATTEMPTS = 3
INGEST_PREFIX = 'ingest/'
DEFAULT_BOOTSTRAP_SERVERS = 'kafka:19092'
DEFAULT_TOPIC = 'stream.media.ingest-events.v1'
TOPIC_PATTERN = re.compile(r'^[A-Za-z0-9._-]{1,249}$')


class HookFailure(Exception):
    """Represent a sanitized failure safe for stderr logs."""


class HookCancelled(Exception):
    """Stop retrying cleanly when MediaMTX terminates the hook process."""


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, request, file_pointer, code, message, headers, new_url):
        return None


def endpoint(value):
    try:
        parsed = urlsplit(value)
        if (parsed.scheme not in ['http', 'https'] or not parsed.hostname
                or parsed.username is not None or parsed.password is not None
                or parsed.query or parsed.fragment):
            raise ValueError
        parsed.port
    except (TypeError, ValueError):
        raise HookFailure('invalid-callback-url') from None
    return value


def bootstrap_servers(value):
    if value == '':
        return []
    if not isinstance(value, str) or not value.strip():
        raise HookFailure('invalid-kafka-bootstrap')
    servers = []
    for raw_item in value.split(','):
        if not raw_item or raw_item != raw_item.strip() or '://' in raw_item:
            raise HookFailure('invalid-kafka-bootstrap')
        try:
            parsed = urlsplit('//' + raw_item)
            port = parsed.port
            if (not parsed.hostname or port is None or port < 1 or port > 65535
                    or parsed.path or parsed.query or parsed.fragment
                    or parsed.username is not None or parsed.password is not None):
                raise ValueError
        except ValueError:
            raise HookFailure('invalid-kafka-bootstrap') from None
        servers.append(raw_item)
    return servers


def topic_name(value):
    if not isinstance(value, str) or value in ('.', '..') or not TOPIC_PATTERN.fullmatch(value):
        raise HookFailure('invalid-kafka-topic')
    return value


def default_producer_factory(servers, timeout_seconds):
    from kafka import KafkaProducer

    timeout_ms = max(200, int(timeout_seconds * 1000))
    return KafkaProducer(
        bootstrap_servers=servers,
        client_id='media-server-hook',
        acks='all',
        enable_idempotence=False,
        retries=0,
        allow_auto_create_topics=False,
        bootstrap_timeout_ms=timeout_ms,
        max_block_ms=timeout_ms,
        request_timeout_ms=timeout_ms,
        delivery_timeout_ms=timeout_ms,
    )


def cancelled(_signal, _frame):
    raise HookCancelled


def deadline_exceeded(_signal, _frame):
    raise HookFailure('deadline-exceeded')


class MediaHook:
    def __init__(self, environment, producer_factory=default_producer_factory):
        self.environment = environment
        self.producer_factory = producer_factory
        self.deadline = time.monotonic() + TOTAL_TIMEOUT

    def remaining(self):
        remaining = self.deadline - time.monotonic()
        if remaining <= 0:
            raise HookFailure('deadline-exceeded')
        return remaining

    def run(self, action):
        if action not in ['online', 'offline']:
            raise HookFailure('invalid-action')
        raw_servers = self.environment.get(
            'STREAM_MEDIA_KAFKA_BOOTSTRAP_SERVERS',
            DEFAULT_BOOTSTRAP_SERVERS,
        )
        servers = bootstrap_servers(raw_servers)
        if not servers:
            return 0
        topic = topic_name(self.environment.get('STREAM_MEDIA_INGEST_TOPIC', DEFAULT_TOPIC))
        path = self.environment.get('MTX_PATH', '')
        if not path.startswith(INGEST_PREFIX):
            raise HookFailure('invalid-ingest-path')
        try:
            ingest_key_id = str(UUID(path[len(INGEST_PREFIX):]))
            source_id = str(UUID(self.environment['MTX_SOURCE_ID']))
        except (KeyError, ValueError):
            raise HookFailure('invalid-source-metadata') from None
        source_type = self.environment.get('MTX_SOURCE_TYPE', '')
        if source_type not in ['rtmpConn', 'rtmpsConn']:
            raise HookFailure('invalid-source-type')

        event = {
            'schemaVersion': 1,
            'eventId': str(uuid4()),
            'eventType': action.upper(),
            'path': INGEST_PREFIX + ingest_key_id,
            'sourceId': source_id,
            'sourceType': source_type,
            'occurredAt': datetime.now(timezone.utc).isoformat().replace('+00:00', 'Z'),
        }
        key_bytes = ingest_key_id.encode('utf-8')
        body = json.dumps(event, separators=(',', ':')).encode('utf-8')

        for attempt in range(MAX_ATTEMPTS):
            timeout = min(REQUEST_TIMEOUT, self.remaining())
            producer = None
            try:
                producer = self.producer_factory(servers, timeout)
                producer.send(topic, key=key_bytes, value=body).get(timeout=timeout)
                return 0
            except HookCancelled:
                raise
            except (ValueError, TypeError) as error:
                print(
                    f'Media event rejected; eventId={event["eventId"]}, reason={type(error).__name__}',
                    file=sys.stderr,
                )
                return 1
            except Exception as error:
                if getattr(error, 'retriable', True) is False:
                    print(
                        f'Media event rejected; eventId={event["eventId"]}, reason={type(error).__name__}',
                        file=sys.stderr,
                    )
                    return 1
            finally:
                if producer is not None:
                    try:
                        producer.close(timeout=min(1.0, max(0.1, self.deadline - time.monotonic())))
                    except Exception:
                        pass

            if attempt + 1 < MAX_ATTEMPTS:
                time.sleep(min(0.2 * (attempt + 1), self.remaining()))

        print(f'Media event unavailable; eventId={event["eventId"]}', file=sys.stderr)
        return 1


def main():
    try:
        if len(sys.argv) != 2:
            raise HookFailure('invalid-action')
        signal.signal(signal.SIGINT, cancelled)
        signal.signal(signal.SIGTERM, cancelled)
        if hasattr(signal, 'setitimer'):
            signal.signal(signal.SIGALRM, deadline_exceeded)
            signal.setitimer(signal.ITIMER_REAL, TOTAL_TIMEOUT)
        return MediaHook(os.environ).run(sys.argv[1])
    except HookCancelled:
        return 0
    except HookFailure as error:
        print(f'Media hook failed; reason={error}', file=sys.stderr)
        return 1
    except Exception:
        print('Media hook failed; reason=unexpected-error', file=sys.stderr)
        return 1
    finally:
        if hasattr(signal, 'setitimer'):
            signal.setitimer(signal.ITIMER_REAL, 0)


if __name__ == '__main__':
    sys.exit(main())
