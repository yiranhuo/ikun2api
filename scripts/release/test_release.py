#!/usr/bin/env python3
"""Offline regression tests for version, notes and archive compatibility."""
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import unittest
import zipfile

ROOT = Path(__file__).resolve().parents[2]

class ReleaseTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        for target in ['backend/scripts', 'backend/cmd/server', 'changelog/0.2.7', 'dist', 'deploy', 'backend/resources', 'frontend/studio', 'bin']:
            (self.root / target).mkdir(parents=True)
        shutil.copy(ROOT / 'backend/scripts/resolve-version.sh', self.root / 'backend/scripts')
        (self.root / 'backend/cmd/server/VERSION').write_text('0.2.7\n')
        (self.root / 'changelog/0.2.7/CHANGELOG.md').write_text('# v0.2.7\n\n## \u65b0\u589e\u529f\u80fd\n\n- \u5b9e\u9645\u66f4\u65b0\n')
        (self.root / 'LICENSE').write_text('fixture')
        (self.root / 'frontend/studio/LICENSE').write_text('MIT fixture')
        (self.root / 'COPYING.GPL').write_text('fixture')
        (self.root / 'NOTICE.md').write_text('fixture')
        (self.root / 'README.md').write_text('fixture')
        self.env = {**os.environ, 'DOCKERHUB_USERNAME': 'Example', 'DOCKERHUB_TOKEN': 'test-only',
                    'GITHUB_REPOSITORY': 'yiranhuo/ikun2api', 'GITHUB_OUTPUT': str(self.root / 'output'),
                    'VERSION': '0.2.7', 'COMMIT': 'abc123', 'BUILD_DATE': '2026-09-19T00:00:00Z',
                    'GHCR_IMAGE': 'ghcr.io/yiranhuo/ikun2api', 'DOCKERHUB_IMAGE': 'example/ikun2api',
                    'IMAGE_DIGEST': 'sha256:test'}
        self.git('init', '-q')
        self.git('add', '.')
        self.git('-c', 'user.name=Test', '-c', 'user.email=test@example.invalid', 'commit', '-qm', 'fixture')

    def git(self, *args):
        return subprocess.run(['git', *args], cwd=self.root, capture_output=True, check=True)

    def prepare(self):
        return subprocess.run(['bash', str(ROOT / 'scripts/release/prepare.sh')], cwd=self.root,
                              env=self.env, capture_output=True, text=True)

    def test_file_version_and_registry_names(self):
        result = self.prepare()
        self.assertEqual(result.returncode, 0, result.stderr)
        output = (self.root / 'output').read_text()
        self.assertIn('version=0.2.7\n', output)
        self.assertIn('ghcr=ghcr.io/yiranhuo/ikun2api', output)
        self.assertNotIn('dockerhub=', output)

    def test_exact_tag_wins(self):
        self.git('tag', 'v0.2.8')
        (self.root / 'changelog/0.2.8').mkdir()
        (self.root / 'changelog/0.2.8/CHANGELOG.md').write_text('New version notes')
        result = self.prepare()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('version=0.2.8', (self.root / 'output').read_text())

    def test_missing_notes_empty_body_and_credentials_stop_early(self):
        notes = self.root / 'changelog/0.2.7/CHANGELOG.md'
        for text in ['', '# v0.2.7\n', '# v0.2.7\n\n## \u65b0\u589e\u529f\u80fd\n']:
            notes.write_text(text)
            self.assertNotEqual(self.prepare().returncode, 0)
        notes.unlink()
        self.assertNotEqual(self.prepare().returncode, 0)
        self.env['GITHUB_OUTPUT'] = ''
        self.assertIn('GITHUB_OUTPUT', self.prepare().stderr)

    def test_notes_render(self):
        subprocess.run(['python3', str(ROOT / 'scripts/release/notes.py')], cwd=self.root, env=self.env, check=True)
        text = (self.root / 'dist/release-notes.md').read_text()
        for expected in ['\u5b9e\u9645\u66f4\u65b0', '## \U0001f4e5 Installation', '## \U0001f4da Documentation', 'yiranhuo/ikun2api', 'abc123', 'sha256:test']:
            self.assertIn(expected, text)
        self.assertNotIn('Wei-Shaw', text)

    def test_all_archives_contain_new_and_legacy_binary_and_checksums(self):
        go = self.root / 'bin/go'
        go.write_text('#!/bin/sh\nwhile [ "$1" != "-o" ]; do shift; done\nshift\nprintf binary > "$1"\n')
        go.chmod(0o755)
        self.env['PATH'] = str(go.parent) + os.pathsep + os.environ['PATH']
        subprocess.run(['bash', str(ROOT / 'scripts/release/build-archives.sh')], cwd=self.root, env=self.env, check=True)
        output = self.root / 'dist/release'
        self.assertEqual(len(list(output.glob('*.tar.gz'))), 4)
        self.assertEqual(len(list(output.glob('*.zip'))), 1)
        with tarfile.open(output / 'ikun2api_0.2.7_linux_amd64.tar.gz') as archive:
            self.assertIn('./ikun2api', archive.getnames())
            self.assertIn('./ikun2api', archive.getnames())
        with zipfile.ZipFile(output / 'ikun2api_0.2.7_windows_amd64.zip') as archive:
            self.assertIn('ikun2api.exe', archive.namelist())
            self.assertIn('ikun2api.exe', archive.namelist())
        subprocess.run(['sha256sum', '-c', 'checksums.txt'], cwd=output, check=True, stdout=subprocess.DEVNULL)



class OAuthBrowserDaemonRelay(unittest.TestCase):
    """The noVNC url handed to the admin dialog must resolve through the relay.

    Regression: an older host copy emitted ``path=<token>/websockify`` so the
    relay saw ``/<token>/websockify`` (not the websocket endpoint) and served
    nothing; the iframe loaded but never connected.
    """

    @classmethod
    def setUpClass(cls):
        import importlib.util
        import sys
        spec = importlib.util.spec_from_file_location(
            'oauth_browser_daemon_under_test',
            ROOT / 'deploy/oauth-browser/oauth_browser_daemon.py',
        )
        mod = importlib.util.module_from_spec(spec)
        sys.modules[spec.name] = mod
        spec.loader.exec_module(mod)
        cls.daemon = mod

    def _session(self):
        import threading
        import types
        return types.SimpleNamespace(
            id='ob-test', token='TOKENVALUE0123456789ABCDEF', status='ready', code='',
            oauth_state='', error='', proxy_id=1, display=':99', created_at=0.0,
            locked=threading.Lock(), ws_port=43210,
        )

    def test_novnc_url_path_resolves_to_websocket_through_relay(self):
        import urllib.parse
        s = self._session()
        snap = self.daemon.snapshot_dict(s, 'https://TARGET')
        parsed = urllib.parse.urlsplit(snap['novnc_url'])
        self.assertEqual(parsed.path, '/oauth-browser-client/ob/TOKENVALUE0123456789ABCDEF/vnc.html')
        query = urllib.parse.parse_qs(parsed.query)
        self.assertEqual(query.get('path'), ['websockify'])
        self.assertEqual(query.get('autoconnect'), ['1'])
        self.assertTrue(snap['ws_url'].endswith('/oauth-browser-client/ob/TOKENVALUE0123456789ABCDEF/websockify'))

        from urllib.parse import urljoin
        # noVNC resolves `path` with new URL(path, location.href).
        ws_location = urljoin(snap['novnc_url'], query['path'][0])
        ws_path = urllib.parse.urlsplit(ws_location).path
        self.assertEqual(ws_path, '/oauth-browser-client/ob/TOKENVALUE0123456789ABCDEF/websockify')
        with self.daemon.SESSIONS_LOCK:
            self.daemon.SESSIONS['ob-test'] = s
        try:
            target, tail, code = self.daemon._resolve_relay_target(ws_path)
            self.assertEqual(code, 200)
            self.assertIs(target, s)
            self.assertEqual(tail, '/websockify')
            # static noVNC assets still resolve
            _, vnc_tail, vnc_code = self.daemon._resolve_relay_target(parsed.path)
            self.assertEqual(vnc_code, 200)
            self.assertEqual(vnc_tail, '/vnc.html')
            _, _, unknown_code = self.daemon._resolve_relay_target('/oauth-browser-client/ob/UNKNOWN/websockify')
            self.assertEqual(unknown_code, 403)
        finally:
            with self.daemon.SESSIONS_LOCK:
                self.daemon.SESSIONS.pop('ob-test', None)


    def test_challenge_verdict_comes_from_real_browser_not_curl(self):
        import types
        import threading

        d = self.daemon
        s = self._session()
        s.status = 'ready'
        s.alive = lambda: True
        s.ready_at = 1000.0
        s.code_found_at = None
        s.challenge_seen_at = None
        s.challenge_cleared_at = None
        s.id = 'ob-chal'
        s.cdp_port = 1
        s.error = ''
        clock = [1001.0]
        orig_time = d.time.time
        orig_targets = d.cdp_targets
        orig_timeout = d.CHALLENGE_TIMEOUT
        orig_code_timeout = d.CODE_TIMEOUT
        d.time.time = lambda: clock[0]
        d.CHALLENGE_TIMEOUT = 20.0
        d.CODE_TIMEOUT = 45.0
        try:
            # Cloudflare interstitial title => challenge timer arms, no verdict yet.
            d.cdp_targets = lambda port: [
                {'type': 'page', 'title': 'Just a moment...', 'url': 'https://claude.ai/login'}]
            d.poll_session(s)
            self.assertIsNotNone(s.challenge_seen_at)
            self.assertEqual(s.status, 'ready')
            clock[0] = 1012.0
            d.poll_session(s)
            self.assertEqual(s.status, 'ready', 'must wait the whole CHALLENGE_TIMEOUT')
            clock[0] = 1022.0
            d.poll_session(s)
            self.assertEqual(s.status, 'blocked_by_exit')
            self.assertEqual(s.error, 'cloudflare_challenge')
        finally:
            d.time.time = orig_time
            d.cdp_targets = orig_targets
            d.CHALLENGE_TIMEOUT = orig_timeout
            d.CODE_TIMEOUT = orig_code_timeout

        # Challenge that clears on its own (the headed-Chrome case) => ready, and
        # the 45s code timeout restarts from the moment the login page appeared.
        s2 = self._session()
        s2.status = 'ready'
        s2.alive = lambda: True
        s2.ready_at = 1000.0
        s2.code_found_at = None
        s2.challenge_seen_at = None
        s2.challenge_cleared_at = None
        s2.id = 'ob-pass'
        s2.cdp_port = 1
        s2.error = ''
        clock[0] = 1002.0
        d.time.time = lambda: clock[0]
        d.cdp_targets = lambda port: [
            {'type': 'page', 'title': 'Just a moment...', 'url': 'https://claude.ai/login'}]
        try:
            d.poll_session(s2)
            clock[0] = 1006.0
            d.cdp_targets = lambda port: [
                {'type': 'page', 'title': 'Sign in or create an account | Claude.ai',
                 'url': 'https://claude.ai/login'}]
            d.poll_session(s2)
            self.assertEqual(s2.status, 'ready')
            self.assertIsNotNone(s2.challenge_cleared_at)
            self.assertEqual(s2.ready_at, 1006.0)
            clock[0] = 1040.0
            d.poll_session(s2)
            self.assertEqual(s2.status, 'ready', 'timer restarted from the cleared challenge')
            clock[0] = 1052.0
            d.poll_session(s2)
            self.assertEqual(s2.status, 'needs_manual')
        finally:
            d.time.time = orig_time
            d.cdp_targets = orig_targets

        # A second interstitial after a cleared one gets a fresh CHALLENGE_TIMEOUT.
        clock[0] = 1010.0
        d.time.time = lambda: clock[0]
        d.cdp_targets = lambda port: [
            {'type': 'page', 'title': 'Just a moment...', 'url': 'https://claude.ai/login'}]
        try:
            s2.challenge_seen_at = None
            s2.ready_at = 1010.0
            s2.status = 'ready'
            d.poll_session(s2)
            self.assertEqual(s2.challenge_seen_at, 1010.0)
            clock[0] = 1020.0
            d.poll_session(s2)
            self.assertEqual(s2.status, 'ready', 'second challenge must not inherit the first stamp')
            clock[0] = 1031.0
            d.poll_session(s2)
            self.assertEqual(s2.status, 'blocked_by_exit')
        finally:
            d.time.time = orig_time
            d.cdp_targets = orig_targets

        self.assertTrue(d.is_challenge_page('Just a moment...'))
        self.assertFalse(d.is_challenge_page('Sign in or create an account | Claude.ai'))
        self.assertFalse(d.is_challenge_page(''))


if __name__ == '__main__':
    unittest.main()
