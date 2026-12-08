import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest
from uuid import uuid4

import fixture


STUB_KAFKA_MODULE = """
import json
import os
from pathlib import Path
import time


class FakeKafkaError(Exception):
    def __init__(self, message, retriable=True):
        super().__init__(message)
        self.retriable = retriable


class _Future:
    def __init__(self, outcome):
        self._outcome = outcome

    def get(self, timeout=None):
        mode = self._outcome.get('mode', 'ok')
        if mode == 'retryable_fail':
            raise FakeKafkaError('simulated-broker-unavailable', retriable=True)
        if mode == 'rejected_fail':
            raise FakeKafkaError('simulated-invalid-topic', retriable=False)
        return self._outcome


class KafkaProducer:
    def __init__(self, **configs):
        self.configs = configs
        self.closed = False
        self.state_dir = Path(os.environ['HOOK_TEST_STATE_DIR'])
        self.calls_file = self.state_dir / 'calls.jsonl'
        self.outcomes = self._load_outcomes()

    def _load_outcomes(self):
        plan_file = self.state_dir / 'plan.json'
        if plan_file.exists():
            return json.loads(plan_file.read_text())
        return {}

    def send(self, topic, value=None, key=None, headers=None, partition=None, timestamp_ms=None):
        entry = {
            'topic': topic,
            'key': key.decode('utf-8') if isinstance(key, bytes) else key,
            'value': value.decode('utf-8') if isinstance(value, bytes) else value,
            'configs': {
                'bootstrap_servers': self.configs.get('bootstrap_servers'),
                'client_id': self.configs.get('client_id'),
                'acks': self.configs.get('acks'),
                'enable_idempotence': self.configs.get('enable_idempotence'),
                'retries': self.configs.get('retries'),
                'allow_auto_create_topics': self.configs.get('allow_auto_create_topics'),
            },
        }
        with self.calls_file.open('a', encoding='utf-8') as handle:
            handle.write(json.dumps(entry) + '\\n')
        return _Future(self.outcomes)

    def close(self, timeout=None):
        self.closed = True
        with (self.state_dir / 'closed.txt').open('a', encoding='utf-8') as handle:
            handle.write('closed\\n')
"""


class HookTest(unittest.TestCase):
    def setUp(self):
        self.temp_dir = Path(tempfile.mkdtemp(prefix='media-hook-test-'))
        kafka_dir = self.temp_dir / 'kafka'
        kafka_dir.mkdir(parents=True, exist_ok=True)
        (kafka_dir / '__init__.py').write_text(STUB_KAFKA_MODULE, encoding='utf-8')
        self.ingest_key_id = str(uuid4())
        self.source_id = str(uuid4())
        python_path = str(self.temp_dir)
        existing_python_path = os.environ.get('PYTHONPATH', '')
        if existing_python_path:
            python_path = python_path + os.pathsep + existing_python_path
        self.environment = dict(
            os.environ,
            PYTHONPATH=python_path,
            HOOK_TEST_STATE_DIR=str(self.temp_dir),
            STREAM_MEDIA_KAFKA_BOOTSTRAP_SERVERS='kafka:19092',
            STREAM_MEDIA_INGEST_TOPIC='stream.media.ingest-events.v1',
            MTX_PATH='ingest/' + self.ingest_key_id,
            MTX_SOURCE_ID=self.source_id,
            MTX_SOURCE_TYPE='rtmpConn',
            MTX_QUERY='token=must-never-be-sent',
        )
        self.process = None

    def tearDown(self):
        if self.process and self.process.poll() is None:
            self.process.kill()
            self.process.communicate()
        shutil.rmtree(self.temp_dir, ignore_errors=True)

    def set_plan(self, mode):
        (self.temp_dir / 'plan.json').write_text(json.dumps({'mode': mode}), encoding='utf-8')

    def read_calls(self):
        calls_file = self.temp_dir / 'calls.jsonl'
        if not calls_file.exists():
            return []
        return [json.loads(line) for line in calls_file.read_text(encoding='utf-8').splitlines() if line]

    def read_close_count(self):
        closed_file = self.temp_dir / 'closed.txt'
        if not closed_file.exists():
            return 0
        return len([line for line in closed_file.read_text(encoding='utf-8').splitlines() if line])

    def launch(self, env=None, action='online'):
        run_env = env if env is not None else self.environment
        self.process = subprocess.Popen(
            [sys.executable, str(fixture.REPO / 'media-server/hooks/media_hook.py'), action],
            env=run_env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
        )

    def test_single_shot_publish_matches_contract_and_redacts_query(self):
        contract = json.loads(
            (fixture.REPO / 'docs/contracts/kafka/media-ingest-event.v1.json').read_text(encoding='utf-8')
        )
        self.launch(action='online')
        stdout, stderr = self.process.communicate(timeout=5)
        self.assertEqual(0, self.process.returncode, stderr.decode('utf-8'))

        calls = self.read_calls()
        self.assertEqual(1, len(calls))
        self.assertEqual(1, self.read_close_count())
        record = calls[0]
        self.assertEqual('stream.media.ingest-events.v1', record['topic'])
        self.assertEqual(self.ingest_key_id, record['key'])
        self.assertEqual(['kafka:19092'], record['configs']['bootstrap_servers'])
        self.assertEqual('all', record['configs']['acks'])
        self.assertFalse(record['configs']['enable_idempotence'])
        self.assertEqual(0, record['configs']['retries'])
        self.assertFalse(record['configs']['allow_auto_create_topics'])

        event = json.loads(record['value'])
        self.assertEqual(set(contract.keys()), set(event.keys()))
        self.assertEqual(1, event['schemaVersion'])
        self.assertEqual('ONLINE', event['eventType'])
        self.assertEqual('ingest/' + self.ingest_key_id, event['path'])
        self.assertEqual(self.source_id, event['sourceId'])
        self.assertEqual('rtmpConn', event['sourceType'])
        self.assertTrue(event['occurredAt'].endswith('Z'))

        raw_output = record['value'].encode('utf-8') + stdout + stderr
        self.assertNotIn(b'must-never-be-sent', raw_output)
        self.assertNotIn('MTX_QUERY', event)

    def test_offline_rtmps_event_is_published(self):
        offline_env = dict(self.environment, MTX_SOURCE_TYPE='rtmpsConn')
        self.launch(env=offline_env, action='offline')
        stdout, stderr = self.process.communicate(timeout=5)
        self.assertEqual(0, self.process.returncode, stderr.decode('utf-8'))
        calls = self.read_calls()
        self.assertEqual(1, len(calls))
        event = json.loads(calls[0]['value'])
        self.assertEqual('OFFLINE', event['eventType'])
        self.assertEqual('rtmpsConn', event['sourceType'])

    def test_transient_failure_retries_three_times_with_identical_event_id(self):
        self.set_plan('retryable_fail')
        self.launch()
        stdout, stderr = self.process.communicate(timeout=5)
        self.assertEqual(1, self.process.returncode)
        calls = self.read_calls()
        self.assertEqual(3, len(calls))
        self.assertEqual(3, self.read_close_count())
        events = [json.loads(call['value']) for call in calls]
        self.assertEqual(1, len({event['eventId'] for event in events}))
        self.assertIn(b'Media event unavailable; eventId=', stderr)

    def test_non_retriable_failure_stops_without_retry(self):
        self.set_plan('rejected_fail')
        self.launch()
        stdout, stderr = self.process.communicate(timeout=5)
        self.assertEqual(1, self.process.returncode)
        self.assertEqual(1, len(self.read_calls()))
        self.assertEqual(1, self.read_close_count())
        self.assertIn(b'Media event rejected; eventId=', stderr)

    def test_empty_bootstrap_servers_is_clean_noop_for_fixtures(self):
        fixture_env = dict(self.environment, STREAM_MEDIA_KAFKA_BOOTSTRAP_SERVERS='')
        self.launch(env=fixture_env)
        stdout, stderr = self.process.communicate(timeout=5)
        self.assertEqual(0, self.process.returncode, stderr.decode('utf-8'))
        self.assertEqual(0, len(self.read_calls()))

    def test_invalid_inputs_fail_without_creating_producer(self):
        for env_override, expected_reason in [
            ({'MTX_PATH': 'invalid/' + str(uuid4())}, b'invalid-ingest-path'),
            ({'MTX_PATH': 'live/' + str(uuid4())}, b'invalid-ingest-path'),
            ({'MTX_SOURCE_TYPE': 'rtmpSource'}, b'invalid-source-type'),
            ({'STREAM_MEDIA_KAFKA_BOOTSTRAP_SERVERS': 'http://kafka:19092'}, b'invalid-kafka-bootstrap'),
            ({'STREAM_MEDIA_KAFKA_BOOTSTRAP_SERVERS': 'kafka'}, b'invalid-kafka-bootstrap'),
            ({'STREAM_MEDIA_INGEST_TOPIC': 'bad topic'}, b'invalid-kafka-topic'),
            ({'STREAM_MEDIA_INGEST_TOPIC': ''}, b'invalid-kafka-topic'),
        ]:
            with self.subTest(env_override=env_override):
                bad_env = dict(self.environment, **env_override)
                self.launch(env=bad_env)
                stdout, stderr = self.process.communicate(timeout=5)
                self.assertEqual(1, self.process.returncode)
                self.assertEqual(0, len(self.read_calls()))
                self.assertIn(b'Media hook failed; reason=' + expected_reason, stderr)


if __name__ == '__main__':
    unittest.main()
