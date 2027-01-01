import io
import json
import math
import os
from pathlib import Path
import shutil
import stat
import subprocess
import sys
import tempfile
import textwrap
import time
import unittest
from unittest.mock import patch
from urllib.parse import quote
from datetime import datetime, timedelta, timezone

import relogin

try:
    from agent_autofill.models import EmailMessage
    from agent_autofill.server import _call
    from agent_autofill.service import AuthCodeError, Broker
    from agent_autofill.storage import Store
except ImportError:
    Broker = None


class WorkflowTests(unittest.TestCase):
    def test_scoped_fresh_response(self):
        calls = []
        def call(method, params):
            calls.append((method, params))
            if method == "match_email_sources":
                return [{}]
            return {"code": "123456", "provenance": {"received_at": "2026-10-21T12:00:05Z"}}
        result = relogin.otp("test@example.test", "2026-10-21T12:00:00Z", call,
                             datetime(2026, 10, 21, 12, 0, 10, tzinfo=timezone.utc))
        self.assertEqual(result, {"code": "123456"})
        self.assertEqual(calls[-1][1]["origin_policy"], "target-origin")
        self.assertEqual(calls[-1][1]["target_origin"], relogin.ORIGIN)
        self.assertEqual(calls[-1][1]["max_age_seconds"], 11)
        self.assertEqual(calls[-1][1]["wait_seconds"], 0)

    def test_same_second_email_date_is_fresh(self):
        def call(method, params):
            return ([{}] if method == "match_email_sources" else
                    {"code": "123456", "provenance": {"received_at": "2026-10-21T12:00:00Z"}})
        self.assertEqual(relogin.otp("test@example.test", "2026-10-21T12:00:00.900Z", call,
                                    datetime(2026, 10, 21, 12, 0, 10, tzinfo=timezone.utc)),
                         {"code": "123456"})

    def test_ambiguous_mailbox_does_not_request_code(self):
        with self.assertRaisesRegex(relogin.WorkflowError, "mailbox_missing_or_ambiguous"):
            relogin.match("test@example.test", lambda *_: [{}, {}])

    def test_subsecond_attempt_and_full_five_minute_window(self):
        start = datetime(2026, 10, 21, 12, 0, 0, 100000, tzinfo=timezone.utc)
        def call(method, params):
            return ([{}] if method == "match_email_sources" else
                    {"code": "123456", "provenance": {"received_at": "2026-10-21T12:00:00Z"}})
        for elapsed in (0.1, 299.95, 300):
            with self.subTest(elapsed=elapsed):
                self.assertEqual(relogin.otp("test@example.test", start.isoformat(), call,
                                            start + timedelta(seconds=elapsed)),
                                 {"code": "123456"})

    def test_future_attempt_in_same_second_does_not_read_mail(self):
        start = datetime(2026, 10, 21, 12, 0, 0, 900000, tzinfo=timezone.utc)
        with self.assertRaisesRegex(relogin.WorkflowError, "request_window_expired_or_not_started"):
            relogin.otp("test@example.test", start.isoformat(), lambda *_: self.fail("read"),
                        start - timedelta(seconds=0.1))

    def test_retrieval_crossing_expiry_rejects_code(self):
        start = datetime(2026, 10, 21, 12, tzinfo=timezone.utc)
        def call(method, params):
            return ([{}] if method == "match_email_sources" else
                    {"code": "123456", "provenance": {"received_at": start.isoformat()}})
        with patch("relogin.datetime", wraps=datetime) as clock:
            clock.now.side_effect = [start + timedelta(seconds=290),
                                     start + timedelta(seconds=291),
                                     start + timedelta(seconds=301)]
            with self.assertRaisesRegex(relogin.WorkflowError, "request_window_expired"):
                relogin.otp("test@example.test", start.isoformat(), call)

    def test_rejects_pre_attempt_as_stale_and_malformed_as_rejected(self):
        cases = [
            ({"code": "123456", "provenance": {"received_at": "2026-10-21T11:59:59Z"}}, "otp_stale"),
            ({"code": "secret-non-code", "provenance": {"received_at": "2026-10-21T12:00:05Z"}}, "otp_response_rejected"),
            ({"code": "123456", "provenance": {"received_at": "2026-10-21T12:00:15Z"}}, "otp_response_rejected"),
        ]
        for result, expected_reason in cases:
            with self.subTest(expected_reason=expected_reason):
                def call(method, params, _res=result):
                    return [{}] if method == "match_email_sources" else _res
                with self.assertRaisesRegex(relogin.WorkflowError, f"^{expected_reason}$"):
                    relogin.otp("test@example.test", "2026-10-21T12:00:00Z", call,
                                datetime(2026, 10, 21, 12, 0, 10, tzinfo=timezone.utc))

    def test_expired_attempt_does_not_read_mail(self):
        with self.assertRaises(relogin.WorkflowError):
            relogin.otp("test@example.test", "2026-10-21T11:00:00Z", lambda *_: self.fail("read"),
                        datetime(2026, 10, 21, 12, tzinfo=timezone.utc))

    def test_rpc_uses_uv_agent_autofill_binary(self):
        result = subprocess.CompletedProcess(
            [], 0, json.dumps({"jsonrpc": "2.0", "id": 1, "result": []}), ""
        )
        with patch.dict(os.environ, {}, clear=True), patch("relogin.subprocess.run", return_value=result) as run:
            relogin.rpc("match_email_sources", {})
        self.assertEqual(run.call_args.args[0][0], relogin.DEFAULT_AGENT_AUTOFILL)

    def test_cua_uses_fmu_binary(self):
        result = subprocess.CompletedProcess([], 0, "ok", "")
        with tempfile.TemporaryDirectory() as tmp:
            with patch.dict(os.environ, {}, clear=True), \
                 patch("relogin.shutil.which", return_value=None), \
                 patch("relogin.Path.home", return_value=Path(tmp)), \
                 patch("relogin.subprocess.run", return_value=result) as run:
                self.assertEqual(relogin.cua_stdin({"code": "1+1"}), "ok")
            self.assertEqual(run.call_args.args[0], [relogin.DEFAULT_FMU])

    def test_resolve_fmu_bin_under_minimal_launchagent_path_and_cua_error_wrapping(self):
        with tempfile.TemporaryDirectory() as tmp:
            fake_home = Path(tmp)
            local_fmu = fake_home / ".local" / "bin" / "fmu"
            local_fmu.parent.mkdir(parents=True)
            local_fmu.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            local_fmu.chmod(0o700)
            with patch.dict(os.environ, {"PATH": "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin"}, clear=True), \
                 patch("relogin.shutil.which", return_value=None), \
                 patch("relogin.Path.home", return_value=fake_home):
                self.assertEqual(relogin.resolve_fmu_bin(), str(local_fmu))

            with patch.dict(os.environ, {"FMU_BIN": "/nonexistent/fmu"}, clear=True):
                with patch("relogin.subprocess.run", side_effect=FileNotFoundError("no fmu")):
                    with self.assertRaisesRegex(relogin.WorkflowError, "^fmu_unavailable$"):
                        relogin.cua_stdin({"code": "1+1"})
                with patch("relogin.subprocess.run", side_effect=subprocess.TimeoutExpired(["fmu"], 5)):
                    with self.assertRaisesRegex(relogin.WorkflowError, "^cua_timeout$"):
                        relogin.cua_stdin({"code": "1+1"})

    def test_rpc_errors_do_not_leak_provider_body(self):
        for result in [subprocess.CompletedProcess([], 1, "synthetic-secret", "synthetic-secret"),
                       subprocess.CompletedProcess([], 0, json.dumps({"id": 1, "error": {"message": "synthetic-secret"}}), "")]:
            with patch("relogin.subprocess.run", return_value=result):
                with self.assertRaises(relogin.WorkflowError) as error:
                    relogin.rpc("match_email_sources", {})
                self.assertNotIn("synthetic-secret", str(error.exception))

    def test_parse_broker_response_classifies_transient_vs_unrecoverable(self):
        cases = [
            ({"id": 1, "error": {"reason": "otp_consumed", "type": "AuthCodeError"}}, "otp_consumed"),
            ({"id": 1, "error": {"type": "TimeoutError", "message": "timed out"}}, "broker_transient_error"),
            ({"id": 1, "error": {"type": "ConnectionResetError", "message": "reset"}}, "broker_transient_error"),
            ({"id": 1, "error": {"type": "IMAPAuthenticationError", "message": "bad creds"}}, "broker_email_auth_failed"),
            ({"id": 1, "error": {"type": "CredentialStoreError", "reason": "keychain_unavailable"}}, "keychain_unavailable"),
            ({"id": 1, "error": {"type": "BrokerError", "message": "email recipient is not configured"}}, "mailbox_missing_or_ambiguous"),
            ({"id": 1, "error": {"type": "BrokerError", "message": "email source is unavailable; run email-test"}}, "broker_email_source_unavailable"),
            ({"id": 1, "error": {"type": "BrokerError", "message": "agent authentication failed"}}, "broker_auth_denied"),
            ({"id": 1, "error": {"type": "RuntimeError", "message": "sensitive-body"}}, "broker_request_failed"),
        ]
        for payload, expected in cases:
            with self.subTest(expected=expected):
                with self.assertRaisesRegex(relogin.WorkflowError, f"^{expected}$") as ctx:
                    relogin.parse_broker_response(json.dumps(payload), 0)
                self.assertNotIn("sensitive-body", str(ctx.exception))

        with patch("relogin.subprocess.run", side_effect=subprocess.TimeoutExpired("agent-autofill", 35)):
            with self.assertRaisesRegex(relogin.WorkflowError, "^broker_timeout$"):
                relogin.rpc("request_auth_code_for_recipient", {})

    def test_otp_state_tracks_consumed_codes_and_message_ids_without_plaintext(self):
        with tempfile.TemporaryDirectory() as tmp:
            state_path = Path(tmp) / "relogin-otp-state.json"
            state = relogin.OtpStateStore(state_path)
            now = datetime(2026, 12, 27, 12, 0, 10, tzinfo=timezone.utc)
            since = "2026-12-27T12:00:00Z"

            def call(method, params):
                if method == "match_email_sources":
                    return [{}]
                return {"code": "654321", "provenance": {"received_at": "2026-12-27T12:00:05Z", "message_id": "msg-1"}}

            self.assertEqual(relogin.otp("user@example.test", since, call, now, state=state), {"code": "654321"})
            raw_disk = state_path.read_text(encoding="utf-8")
            self.assertNotIn("654321", raw_disk)
            self.assertEqual(state_path.stat().st_mode & 0o777, 0o600)

            # Separate process/store instance refuses to resubmit the same code or message_id.
            reloaded = relogin.OtpStateStore(state_path)
            with self.assertRaisesRegex(relogin.WorkflowError, "^otp_consumed$"):
                relogin.otp("user@example.test", since, call, now, state=reloaded)

            def call_same_msg_new_code(method, params):
                if method == "match_email_sources":
                    return [{}]
                return {"code": "999999", "provenance": {"received_at": "2026-12-27T12:00:06Z", "message_id": "msg-1"}}

            with self.assertRaisesRegex(relogin.WorkflowError, "^otp_consumed$"):
                relogin.otp("user@example.test", since, call_same_msg_new_code, now, state=reloaded)

    def test_fill_otp_retries_consumed_stale_and_transient_but_fails_fast_on_unrecoverable(self):
        now = datetime(2026, 12, 27, 12, 0, 10, tzinfo=timezone.utc)
        since = "2026-12-27T12:00:00Z"
        state = relogin.OtpStateStore(None)
        self.assertTrue(state.mark_consumed("user@example.test", "111111", "old-msg", now))

        # Sequence: stale pre-request -> consumed code -> transient broker error -> fresh code
        responses = iter([
            {"code": "222222", "provenance": {"received_at": "2026-12-27T11:59:50Z", "message_id": "stale-msg"}},
            {"code": "111111", "provenance": {"received_at": "2026-12-27T12:00:01Z", "message_id": "old-msg"}},
            relogin.WorkflowError("broker_transient_error"),
            {"code": "333333", "provenance": {"received_at": "2026-12-27T12:00:05Z", "message_id": "fresh-msg"}},
        ])
        sleeps = []
        cua_calls = []

        def fake_call(method, params):
            if method == "match_email_sources":
                return [{}]
            item = next(responses)
            if isinstance(item, Exception):
                raise item
            return item

        def fake_cua(payload, *, log=False, timeout=35):
            cua_calls.append(payload)
            return "submitted"

        res = relogin.fill_otp(
            "user@example.test",
            since,
            42,
            call=fake_call,
            cua_call=fake_cua,
            poll_attempts=6,
            poll_interval=2.0,
            transient_retries=2,
            state=state,
            now_fn=lambda: now,
            sleep_fn=sleeps.append,
        )
        self.assertEqual(res, {"status": "otp_submitted", "chrome_tab_id": 42})
        self.assertEqual(len(sleeps), 3)
        self.assertEqual(len(cua_calls), 1)
        self.assertIn("333333", cua_calls[0]["code"])

        # Unrecoverable broker error fails fast on attempt 1 with zero sleeps.
        unrec_sleeps = []
        attempts = 0
        def fail_unrecoverable(method, params):
            nonlocal attempts
            if method == "match_email_sources":
                return [{}]
            attempts += 1
            raise relogin.WorkflowError("broker_email_auth_failed")

        with self.assertRaisesRegex(relogin.WorkflowError, "^broker_email_auth_failed$"):
            relogin.fill_otp(
                "user@example.test",
                since,
                42,
                call=fail_unrecoverable,
                cua_call=fake_cua,
                poll_attempts=5,
                state=state,
                now_fn=lambda: now,
                sleep_fn=unrec_sleeps.append,
            )
        self.assertEqual(attempts, 1)
        self.assertEqual(unrec_sleeps, [])

    def test_resend_otp_cooldown_cap_and_429_retry_after_handling(self):
        with tempfile.TemporaryDirectory() as tmp:
            state = relogin.OtpStateStore(Path(tmp) / "otp-state.json")
            clock = [datetime(2026, 12, 27, 12, 0, 0, tzinfo=timezone.utc)]
            sleeps = []

            def fake_sleep(sec):
                sleeps.append(sec)
                clock[0] = clock[0] + timedelta(seconds=sec)

            # Initial OTP requested at 12:00:00Z; resend at 12:00:20Z must respect 60s cooldown.
            state.record_request("user@example.test", clock[0])
            clock[0] = datetime(2026, 12, 27, 12, 0, 20, tzinfo=timezone.utc)

            with self.assertRaises(relogin.WorkflowError) as err:
                relogin.resend_otp(
                    "user@example.test",
                    77,
                    cua_call=lambda *_, **__: self.fail("should not click during cooldown"),
                    state=state,
                    wait=False,
                    now_fn=lambda: clock[0],
                )
            self.assertEqual(err.exception.reason, "otp_resend_cooldown")
            self.assertEqual(err.exception.details["retry_after_seconds"], 40)

            # With wait=True, it sleeps the remaining 40s, clicks once, and observes 200 OK.
            cua_calls = []
            def ok_resend(payload, *, log=False, timeout=35):
                cua_calls.append(payload)
                return 'RESEND_RESULT={"clicked": true, "status": 200, "retry_after": null}\n'

            res = relogin.resend_otp(
                "user@example.test",
                77,
                cua_call=ok_resend,
                state=state,
                wait=True,
                now_fn=lambda: clock[0],
                sleep_fn=fake_sleep,
            )
            self.assertEqual(sleeps, [40.0])
            self.assertEqual(res, {"status": "otp_resent", "since": "2026-12-27T12:01:00Z", "chrome_tab_id": 77})
            self.assertEqual(len(cua_calls), 1)

            # Advance past cooldown; next resend hits HTTP 429 with Retry-After: 90.
            clock[0] = clock[0] + timedelta(seconds=65)
            def rate_limited(payload, *, log=False, timeout=35):
                return 'RESEND_RESULT={"clicked": true, "status": 429, "retry_after": "90"}\n'

            with self.assertRaises(relogin.WorkflowError) as rl_err:
                relogin.resend_otp(
                    "user@example.test",
                    77,
                    cua_call=rate_limited,
                    state=state,
                    wait=True,
                    now_fn=lambda: clock[0],
                    sleep_fn=fake_sleep,
                )
            self.assertEqual(rl_err.exception.reason, "otp_resend_rate_limited")
            self.assertEqual(rl_err.exception.details["retry_after_seconds"], 90)

            # A subsequent immediate call honors persisted Retry-After (and does not click).
            reloaded = relogin.OtpStateStore(Path(tmp) / "otp-state.json")
            with self.assertRaises(relogin.WorkflowError) as rl_err2:
                relogin.resend_otp(
                    "user@example.test",
                    77,
                    cua_call=lambda *_, **__: self.fail("must not hammer during 429 backoff"),
                    state=reloaded,
                    wait=False,
                    now_fn=lambda: clock[0] + timedelta(seconds=10),
                )
            self.assertEqual(rl_err2.exception.reason, "otp_resend_rate_limited")
            self.assertEqual(rl_err2.exception.details["retry_after_seconds"], 80)

            # After backoff expires, a second successful resend hits the rolling cap (max_resends=2).
            clock[0] = clock[0] + timedelta(seconds=95)
            res2 = relogin.resend_otp(
                "user@example.test",
                77,
                cua_call=ok_resend,
                state=reloaded,
                wait=True,
                now_fn=lambda: clock[0],
                sleep_fn=fake_sleep,
            )
            self.assertEqual(res2["status"], "otp_resent")

            clock[0] = clock[0] + timedelta(seconds=65)
            with self.assertRaisesRegex(relogin.WorkflowError, "^otp_resend_limit_reached$"):
                relogin.resend_otp(
                    "user@example.test",
                    77,
                    cua_call=lambda *_, **__: self.fail("must not exceed rolling resend cap"),
                    state=reloaded,
                    wait=True,
                    now_fn=lambda: clock[0],
                    sleep_fn=fake_sleep,
                )

    def test_parse_retry_after_delta_and_http_date(self):
        now = datetime(2026, 12, 27, 12, 0, 0, tzinfo=timezone.utc)
        self.assertEqual(relogin.parse_retry_after("45", now), 45)
        self.assertEqual(relogin.parse_retry_after("Sun, 27 Dec 2026 12:02:30 GMT", now), 150)
        self.assertEqual(relogin.parse_retry_after(None, now), relogin.DEFAULT_RATE_LIMIT_BACKOFF_SECONDS)
        self.assertEqual(relogin.parse_retry_after("not-a-date", now), relogin.DEFAULT_RATE_LIMIT_BACKOFF_SECONDS)

    def test_staged_codex_login_timeout_port_validation_and_cleanup(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            args_log = root / "args.json"
            fake_qs = root / "fake-quotaswitch"
            fake_qs.write_text(textwrap.dedent(f"""\
                #!{sys.executable}
                import json, sys, time
                from pathlib import Path
                Path({str(args_log)!r}).write_text(json.dumps(sys.argv[1:]))
                port = sys.argv[sys.argv.index("--alias") + 1] if "--alias" in sys.argv else "1455"
                print(f"Open this URL:\\n  https://auth.openai.com/oauth/authorize?redirect_uri=http%3A%2F%2Flocalhost%3A{{port}}%2Fauth%2Fcallback&state=abc", flush=True)
                time.sleep(30)
            """), encoding="utf-8")
            fake_qs.chmod(fake_qs.stat().st_mode | stat.S_IXUSR)

            with patch.dict(os.environ, {"QUOTASWITCH_BIN": str(fake_qs)}):
                # Rejects hijacked non-1455 port and cleans up process immediately.
                with self.assertRaisesRegex(relogin.WorkflowError, "^oauth_callback_port_busy$"):
                    relogin.start_staged_codex_login(root / "stage-bad", "54321", login_timeout=600)

                # Passes --timeout 600s, stays alive, and cleans up reliably on context exit.
                with relogin.start_staged_codex_login(root / "stage-ok", "1455", login_timeout=600) as staged:
                    self.assertTrue(staged.is_alive())
                    self.assertEqual(staged.redirect_uri, "http://localhost:1455/auth/callback")
                    recorded = json.loads(args_log.read_text(encoding="utf-8"))
                    self.assertEqual(recorded[:4], ["login", "codex", "--no-activate", "--no-browser"])
                    self.assertIn("--timeout", recorded)
                    self.assertIn("600s", recorded)
                self.assertFalse(staged.is_alive())

    def test_validate_callback_redirect_uri_enforces_http_loopback_and_port(self):
        for good in (
            "http://localhost:1455/auth/callback",
            "http://127.0.0.1:1455/auth/callback",
            "http://[::1]:1455/auth/callback",
        ):
            auth_url = f"https://auth.openai.com/oauth/authorize?redirect_uri={quote(good, safe='')}&state=abc"
            self.assertEqual(relogin._validate_callback_redirect_uri(auth_url, expected_port=1455), good)

        for bad in (
            "http://evil.example:1455/auth/callback",
            "https://localhost:1455/auth/callback",
            "http://localhost:notaport/auth/callback",
            "http://localhost:99999/auth/callback",
            "http://[::1/auth/callback",
            "http://localhost:1455/other",
        ):
            auth_url = f"https://auth.openai.com/oauth/authorize?redirect_uri={quote(bad, safe='')}&state=abc"
            with self.assertRaisesRegex(relogin.WorkflowError, "^oauth_authorize_url_unavailable$"):
                relogin._validate_callback_redirect_uri(auth_url, expected_port=1455)

    def test_start_staged_codex_login_cleans_up_child_on_malformed_port_or_non_local_host(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            pid_file = root / "child.pid"
            fake_qs = root / "fake-quotaswitch"
            fake_qs.write_text(textwrap.dedent(f"""\
                #!{sys.executable}
                import os, sys, time
                from pathlib import Path
                from urllib.parse import quote
                Path({str(pid_file)!r}).write_text(str(os.getpid()))
                redirect = sys.argv[sys.argv.index("--alias") + 1]
                print(f"Open this URL:\\n  https://auth.openai.com/oauth/authorize?redirect_uri={{quote(redirect, safe='')}}&state=abc", flush=True)
                time.sleep(30)
            """), encoding="utf-8")
            fake_qs.chmod(fake_qs.stat().st_mode | stat.S_IXUSR)

            with patch.dict(os.environ, {"QUOTASWITCH_BIN": str(fake_qs)}):
                for idx, bad_redirect in enumerate((
                    "http://localhost:notaport/auth/callback",
                    "http://[::1/auth/callback",
                    "http://evil.example:1455/auth/callback",
                    "https://localhost:1455/auth/callback",
                )):
                    pid_file.unlink(missing_ok=True)
                    with self.assertRaisesRegex(relogin.WorkflowError, "^oauth_authorize_url_unavailable$"):
                        relogin.start_staged_codex_login(root / f"stage-{idx}", bad_redirect, login_timeout=600)
                    child_pid = int(pid_file.read_text(encoding="utf-8").strip())
                    with self.assertRaises(ProcessLookupError):
                        os.kill(child_pid, 0)

    def test_resend_js_intercepts_xhr_and_fetch_429_without_recording_success(self):
        node = shutil.which("node")
        self.assertIsNotNone(node, "node is required to execute resend interceptor JS")
        js_expr = relogin._build_resend_js("")
        harness = textwrap.dedent(f"""\
            const mode = process.argv[1];
            const resendBtn = {{
              innerText: 'Resend email',
              disabled: false,
              getBoundingClientRect: () => ({{ width: 100, height: 30 }}),
              click() {{
                if (mode === 'xhr429') {{
                  const xhr = new window.XMLHttpRequest();
                  xhr.open('POST', 'https://auth.openai.com/api/accounts/email-otp/resend');
                  xhr.send('{{}}');
                }} else if (mode === 'fetch429') {{
                  window.fetch('/api/accounts/email-otp/resend', {{ method: 'POST' }});
                }}
              }},
            }};
            global.document = {{
              querySelector: () => null,
              querySelectorAll: () => [resendBtn],
            }};
            global.getComputedStyle = () => ({{ visibility: 'visible', display: 'inline-block' }});
            function FakeXHR() {{
              this._listeners = {{}};
              this.status = 0;
              this.responseURL = '';
            }}
            FakeXHR.prototype.addEventListener = function(ev, fn) {{
              (this._listeners[ev] = this._listeners[ev] || []).push(fn);
            }};
            FakeXHR.prototype.open = function(method, url) {{
              this._url = url;
            }};
            FakeXHR.prototype.send = function() {{
              setTimeout(() => {{
                this.status = 429;
                this.responseURL = this._url;
                for (const fn of (this._listeners.loadend || [])) fn();
              }}, 10);
            }};
            FakeXHR.prototype.getResponseHeader = function(name) {{
              return name.toLowerCase() === 'retry-after' ? '75' : null;
            }};
            const origXhrOpen = FakeXHR.prototype.open;
            const origXhrSend = FakeXHR.prototype.send;
            const origFetch = async (url) => ({{
              status: 429,
              url: typeof url === 'string' ? url : '',
              headers: {{ get: (k) => (k.toLowerCase() === 'retry-after' ? '45' : null) }},
            }});
            global.window = {{ fetch: origFetch, XMLHttpRequest: FakeXHR }};
            (async () => {{
              const raw = await {js_expr};
              if (window.fetch !== origFetch) throw new Error('fetch not restored');
              if (FakeXHR.prototype.open !== origXhrOpen) throw new Error('xhr.open not restored');
              if (FakeXHR.prototype.send !== origXhrSend) throw new Error('xhr.send not restored');
              console.log('RESEND_RESULT=' + raw);
            }})().catch((err) => {{
              console.error(err);
              process.exit(1);
            }});
        """)

        xhr_proc = subprocess.run([node, "-e", harness, "xhr429"], capture_output=True, text=True, check=True)
        self.assertEqual(
            relogin.parse_resend_result(xhr_proc.stdout),
            {"clicked": True, "status": 429, "retry_after": "75"},
        )

        fetch_proc = subprocess.run([node, "-e", harness, "fetch429"], capture_output=True, text=True, check=True)
        self.assertEqual(
            relogin.parse_resend_result(fetch_proc.stdout),
            {"clicked": True, "status": 429, "retry_after": "45"},
        )

        with tempfile.TemporaryDirectory() as tmp:
            state_path = Path(tmp) / "otp-state.json"
            state = relogin.OtpStateStore(state_path)
            now = datetime(2026, 12, 27, 12, 0, 0, tzinfo=timezone.utc)
            with self.assertRaises(relogin.WorkflowError) as err:
                relogin.resend_otp(
                    "user@example.test",
                    77,
                    cua_call=lambda *_, **__: xhr_proc.stdout,
                    state=state,
                    wait=False,
                    now_fn=lambda: now,
                )
            self.assertEqual(err.exception.reason, "otp_resend_rate_limited")
            self.assertEqual(err.exception.details["retry_after_seconds"], 75)
            reloaded = relogin.OtpStateStore(state_path)
            retry_wait, _, resend_count = reloaded.resend_status("user@example.test", now)
            self.assertEqual(math.ceil(retry_wait), 75)
            self.assertEqual(resend_count, 0)

    def test_main_propagates_unexpected_internal_errors_and_formats_workflow_errors(self):
        with patch.object(sys, "argv", ["relogin.py", "plan"]), patch.object(
            relogin, "plan", side_effect=RuntimeError("corrupt_internal_state")
        ):
            with self.assertRaisesRegex(RuntimeError, "corrupt_internal_state"):
                relogin.main()

        stdout = io.StringIO()
        with patch.object(sys, "argv", ["relogin.py", "plan"]), patch.object(
            relogin, "plan", side_effect=relogin.WorkflowError("codex_accounts_missing")
        ), patch.object(sys, "stdout", stdout):
            code = relogin.main()
        self.assertEqual(code, 1)
        self.assertEqual(json.loads(stdout.getvalue()), {"status": "blocked", "reason": "codex_accounts_missing"})

    def test_delegate_cua_login_aborts_immediately_if_callback_listener_exits_early(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            fake_delegate = root / "fake-delegate.py"
            fake_delegate.write_text("import time\ntime.sleep(30)\n", encoding="utf-8")

            dying_listener = subprocess.Popen([sys.executable, "-c", "import sys, time; time.sleep(0.15); sys.exit(1)"], stdout=subprocess.PIPE)
            staged = relogin.StagedCodexLogin(
                dying_listener,
                root / "missing-accounts.json",
                "https://auth.openai.com/oauth/authorize?redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fauth%2Fcallback",
                "http://localhost:1455/auth/callback",
            )
            started = time.monotonic()
            with staged, patch.dict(os.environ, {"GPT_DELEGATE_BIN": str(fake_delegate)}):
                with self.assertRaisesRegex(relogin.WorkflowError, "^oauth_callback_listener_exited_early$"):
                    relogin.delegate_cua_login("goal", "gpt-6.2-astra", dict(os.environ), staged=staged, timeout=15, poll_interval=0.05)
            self.assertLess(time.monotonic() - started, 5.0)

    def test_delegate_cua_login_completes_when_callback_succeeds(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            staged_file = root / "accounts.json"
            fake_delegate = root / "fake-delegate.py"
            fake_delegate.write_text(
                'import json, time; time.sleep(0.2); print(json.dumps({"status": "completed", "summary": "done"}), flush=True)\n',
                encoding="utf-8",
            )
            succeeding_listener = subprocess.Popen(
                [sys.executable, "-c", f"from pathlib import Path; import time; time.sleep(0.1); Path({str(staged_file)!r}).write_text('{{}}')"],
                stdout=subprocess.PIPE,
            )
            staged = relogin.StagedCodexLogin(
                succeeding_listener,
                staged_file,
                "https://auth.openai.com/oauth/authorize?redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fauth%2Fcallback",
                "http://localhost:1455/auth/callback",
            )
            with staged, patch.dict(os.environ, {"GPT_DELEGATE_BIN": str(fake_delegate)}):
                res = relogin.delegate_cua_login("goal", "gpt-6.2-astra", dict(os.environ), staged=staged, timeout=15, poll_interval=0.05)
            self.assertEqual(res["status"], "completed")

    def test_backup_bytes_and_permissions(self):
        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ, {}, clear=True):
            home = Path(tmp)
            (home / ".codex-switcher").mkdir()
            (home / ".codex").mkdir()
            (home / ".codex-switcher/accounts.json").write_bytes(b"synthetic-accounts")
            (home / ".codex/auth.json").write_bytes(b"synthetic-auth")
            folder = Path(relogin.backup(home)["path"])
            self.assertEqual(folder.stat().st_mode & 0o777, 0o700)
            self.assertEqual((folder / "accounts.json").read_bytes(), b"synthetic-accounts")
            self.assertEqual((folder / "codex-auth.json").read_bytes(), b"synthetic-auth")
            self.assertEqual((folder / "accounts.json").stat().st_mode & 0o777, 0o600)

    def test_native_backup_precedes_legacy(self):
        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ, {}, clear=True):
            home = Path(tmp)
            native = home / "Library/Application Support/quotaswitch/codex"
            native.mkdir(parents=True)
            (native / "accounts.json").write_bytes(b"native-accounts")
            legacy = home / ".codex-switcher"
            legacy.mkdir()
            (legacy / "accounts.json").write_bytes(b"legacy-accounts")
            folder = Path(relogin.backup(home)["path"])
            self.assertEqual((folder / "accounts.json").read_bytes(), b"native-accounts")
            self.assertEqual(folder.parent, native.parent / "backups")

    def test_isolated_config_home_does_not_copy_legacy(self):
        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ, {}, clear=True):
            home = Path(tmp)
            legacy = home / ".codex-switcher"
            legacy.mkdir()
            (legacy / "accounts.json").write_bytes(b"legacy-accounts")
            with patch.dict(os.environ, {"QUOTASWITCH_HOME": str(home / "stage")}):
                with self.assertRaisesRegex(relogin.WorkflowError, "codex_accounts_missing"):
                    relogin.backup(home)

    def test_build_relogin_plan_selects_logged_in_helper_and_groups_workspaces(self):
        def make_jwt(sub, email, ws):
            import base64
            claims = {
                "sub": sub,
                "email": email,
                "https://api.openai.com/auth": {"chatgpt_account_id": ws},
            }
            body = base64.urlsafe_b64encode(json.dumps(claims).encode()).decode().rstrip("=")
            return f"e30.{body}.sig"

        accounts_doc = {
            "active_account_id": "seat-active-ok",
            "accounts": [
                {
                    "id": "seat-ws1",
                    "name": "multi@example.test",
                    "email": "multi@example.test",
                    "auth_mode": "chat_g_p_t",
                    "auth_data": {"id_token": make_jwt("auth0|u1", "multi@example.test", "ws-1"), "account_id": "ws-1"},
                },
                {
                    "id": "seat-ws2",
                    "name": "MultiWS2",
                    "email": "multi@example.test",
                    "auth_mode": "chat_g_p_t",
                    "auth_data": {"id_token": make_jwt("auth0|u1", "multi@example.test", "ws-2"), "account_id": "ws-2"},
                },
                {
                    "id": "seat-active-ok",
                    "name": "helper@example.test",
                    "email": "helper@example.test",
                    "auth_mode": "chat_g_p_t",
                    "auth_data": {"id_token": make_jwt("google-oauth2|g1", "helper@example.test", "ws-h"), "account_id": "ws-h"},
                },
            ],
        }
        usage_rows = [
            {"id": "seat-ws1", "usage_error": "refresh_failed"},
            {"id": "seat-ws2", "usage_error": "refresh_failed"},
            {"id": "seat-active-ok", "active": True, "usage": {"weekly": {"remaining_percent": 92}}},
        ]
        planned = relogin.build_relogin_plan(accounts_doc, usage_rows)
        self.assertEqual(planned["helper_account"]["id"], "seat-active-ok")
        self.assertEqual(planned["helper_account"]["provider"], "google-oauth2")
        self.assertEqual([r["id"] for r in planned["logged_out"]], ["seat-ws1", "seat-ws2"])
        self.assertTrue(planned["logged_out"][0]["prompt_login"])
        self.assertFalse(planned["logged_out"][1]["prompt_login"])

    def test_merge_staged_account_enforces_identity_and_preserves_row(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            accounts_path = root / "codex/accounts.json"
            codex_home = root / ".codex"
            accounts_path.parent.mkdir(parents=True)
            codex_home.mkdir(parents=True)
            orig = {
                "version": 1,
                "active_account_id": "other-id",
                "accounts": [
                    {
                        "id": "target-row",
                        "name": "CustomAlias",
                        "email": "user@example.test",
                        "auth_mode": "chat_g_p_t",
                        "auth_data": {"type": "chat_g_p_t", "access_token": "old", "refresh_token": "old", "account_id": "ws-target"},
                        "created_at": "2026-10-01T00:00:00Z",
                    }
                ],
            }
            accounts_path.write_text(json.dumps(orig), encoding="utf-8")

            wrong_stage = root / "wrong.json"
            wrong_stage.write_text(json.dumps({
                "accounts": [{
                    "email": "wrong@example.test",
                    "auth_data": {"access_token": "new-a", "refresh_token": "new-r", "account_id": "ws-target"},
                }]
            }), encoding="utf-8")
            row = {"id": "target-row", "email": "user@example.test", "workspace_id": "ws-target", "active": False}
            with self.assertRaisesRegex(relogin.WorkflowError, "identity_mismatch_email"):
                relogin.merge_staged_account(accounts_path, codex_home, row, wrong_stage)

            good_stage = root / "good.json"
            good_stage.write_text(json.dumps({
                "accounts": [{
                    "email": "user@example.test",
                    "plan_type": "team",
                    "auth_data": {"id_token": "id-new", "access_token": "new-a", "refresh_token": "new-r", "account_id": "ws-target"},
                }]
            }), encoding="utf-8")
            relogin.merge_staged_account(accounts_path, codex_home, row, good_stage)
            merged = json.loads(accounts_path.read_text(encoding="utf-8"))
            self.assertEqual(merged["active_account_id"], "other-id")
            self.assertEqual(merged["accounts"][0]["id"], "target-row")
            self.assertEqual(merged["accounts"][0]["name"], "CustomAlias")
            self.assertEqual(merged["accounts"][0]["auth_data"]["refresh_token"], "new-r")

    def test_fill_otp_never_returns_secret_code(self):
        cua_payloads = []
        def fake_rpc(method, params):
            if method == "match_email_sources":
                return [{}]
            return {"code": "654321", "provenance": {"received_at": datetime.now(timezone.utc).isoformat()}}
        def fake_cua(payload, *, log=False, timeout=35):
            self.assertFalse(log)
            cua_payloads.append(payload)
            return "submitted"
        since = datetime.now(timezone.utc).isoformat()
        res = relogin.fill_otp("user@example.test", since, 42, call=fake_rpc, cua_call=fake_cua, poll_attempts=1)
        self.assertEqual(res, {"status": "otp_submitted", "chrome_tab_id": 42})
        self.assertNotIn("654321", json.dumps(res))
        self.assertEqual(len(cua_payloads), 1)

    def test_build_relogin_plan_respects_auth_status_invalid_transient_and_exhausted(self):
        accounts_doc = {
            "active_account_id": "a-valid",
            "accounts": [
                {"id": "a-valid", "name": "Valid", "email": "ok@example.test", "auth_mode": "chat_g_p_t", "auth_data": {"account_id": "ws-ok"}},
                {"id": "a-invalid-no-err", "name": "InvalidOnly", "email": "inv@example.test", "auth_mode": "chat_g_p_t", "auth_data": {"account_id": "ws-inv"}},
                {"id": "a-transient", "name": "RateLimited", "email": "rl@example.test", "auth_mode": "chat_g_p_t", "auth_data": {"account_id": "ws-rl"}},
                {"id": "a-exhausted", "name": "Exhausted", "email": "exh@example.test", "auth_mode": "chat_g_p_t", "auth_data": {"account_id": "ws-exh"}},
            ],
        }
        usage_rows = [
            {"id": "a-valid", "auth_status": "valid", "usage": {"five_hour": {"remaining_percent": 80}, "weekly": {"remaining_percent": 90}}},
            {"id": "a-invalid-no-err", "auth_status": "invalid", "auth_reason": "relogin required: refresh_token_reused", "usage_error": ""},
            {"id": "a-transient", "auth_status": "transient", "auth_reason": "rate limited (HTTP 429)", "usage_error": "refresh_failed"},
            {"id": "a-exhausted", "auth_status": "quota_exhausted", "auth_reason": "OAuth healthy; quota exhausted", "usage": {"five_hour": {"remaining_percent": 0}, "weekly": {"remaining_percent": 0}}},
        ]
        planned = relogin.build_relogin_plan(accounts_doc, usage_rows)
        self.assertEqual(planned["helper_account"]["id"], "a-valid")
        self.assertEqual([r["id"] for r in planned["logged_out"]], ["a-invalid-no-err"])
        self.assertEqual(planned["logged_out"][0]["auth_status"], "invalid")

    def test_usage_contract(self):
        with patch.object(relogin.subprocess, "run") as run:
            run.return_value = subprocess.CompletedProcess([], 0, '{"data":{"accounts":[]}}')
            self.assertEqual(relogin.fetch_usage_rows("qs"), [])
            self.assertEqual(run.call_args.args[0], ["qs", "--json", "account", "usage", "--provider", "codex", "--all"])
            for code, raw in [(0, "{}"), (0, "bad"), (2, '{"error":{"code":"usage"}}')]:
                run.return_value = subprocess.CompletedProcess([], code, raw)
                with self.assertRaisesRegex(relogin.WorkflowError, "quotaswitch_usage_unavailable"):
                    relogin.fetch_usage_rows("qs")

    def test_verify_renewed_row_rejects_unhealthy_auth_status(self):
        fake = subprocess.CompletedProcess(
            args=["quotaswitch"],
            returncode=0,
            stdout=json.dumps({"data": {"accounts": [{"id": "a-1", "auth_status": "invalid", "usage_error": ""}]}}),
            stderr="",
        )
        with unittest.mock.patch.object(relogin.subprocess, "run", return_value=fake):
            with self.assertRaisesRegex(relogin.WorkflowError, "post_login_still_unhealthy"):
                relogin.verify_renewed_row("a-1")

    def test_pace_before_account_spaces_accounts_and_honors_429_cooldown(self):
        now = datetime(2026, 12, 27, 20, 0, 0, tzinfo=timezone.utc)
        state = relogin.OtpStateStore(None)
        state.record_rate_limit("rl@example.test", now, 25)
        slept = []
        relogin.pace_before_account(
            1,
            {"provider": "auth0", "email": "rl@example.test"},
            state,
            inter_account_delay=3.0,
            max_rate_limit_wait=60,
            now_fn=lambda: now,
            sleep_fn=slept.append,
        )
        self.assertEqual(slept, [3.0, 25.0])

        state.record_rate_limit("long@example.test", now, 300)
        with self.assertRaisesRegex(relogin.WorkflowError, "otp_resend_rate_limited"):
            relogin.pace_before_account(
                0,
                {"provider": "auth0", "email": "long@example.test"},
                state,
                inter_account_delay=3.0,
                max_rate_limit_wait=120,
                now_fn=lambda: now,
                sleep_fn=slept.append,
            )

    def test_direct_fmu_driver_auth0_email_otp_resend_workspace_and_callback(self):
        clock = [datetime(2026, 12, 27, 21, 0, 0, tzinfo=timezone.utc)]
        otp_state = relogin.OtpStateStore(None)
        sleeps = []

        def fake_sleep(sec):
            sleeps.append(sec)
            clock[0] = clock[0] + timedelta(seconds=sec)

        class FakeStaged:
            def __init__(self):
                self.done = False
            def is_alive(self):
                return not self.done
            def completed(self):
                return self.done

        staged = FakeStaged()
        page_states = iter([
            {"state": "email_screen", "url": "https://auth.openai.com/log-in", "has_google_btn": True},
            {"state": "password_screen", "url": "https://auth.openai.com/log-in/password", "has_otp_switch": True},
            {"state": "otp_screen", "url": "https://auth.openai.com/email-verification"},
            {"state": "otp_screen", "url": "https://auth.openai.com/email-verification"},
            {"state": "workspace_screen", "url": "https://auth.openai.com/workspace", "has_matching_workspace": True, "workspace_count": 2, "has_continue_btn": True},
            {"state": "callback_complete", "url": "http://localhost:1455/auth/callback?code=abc"},
        ])

        otp_attempts = [0]
        def fake_rpc(method, params):
            if method == "match_email_sources":
                return [{}]
            otp_attempts[0] += 1
            # First OTP poll returns stale code before resend; after resend returns fresh code.
            if otp_attempts[0] <= 10:
                return {"code": "111111", "provenance": {"received_at": "2026-12-27T20:55:00Z", "message_id": "stale-1"}}
            return {"code": "654321", "provenance": {"received_at": clock[0].strftime("%Y-%m-%dT%H:%M:%SZ"), "message_id": "fresh-2"}}

        actions = []
        def fake_cua(payload, *, log=False, timeout=35):
            self.assertFalse(log)
            code = payload["code"]
            if "PAGE_STATE=" in code:
                snap = next(page_states)
                if snap["state"] == "callback_complete":
                    staged.done = True
                return "PAGE_STATE=" + json.dumps(snap)
            if "RESEND_RESULT=" in code:
                actions.append("resend")
                return 'RESEND_RESULT={"clicked": true, "status": 200, "retry_after": null}'
            if "ACTION_RESULT=" in code:
                actions.append("action")
                return 'ACTION_RESULT={"ok": true}'
            actions.append("fill_otp")
            return "submitted"

        row = {"id": "seat-1", "email": "seat@example.test", "workspace_id": "ws-target", "provider": "auth0"}
        res = relogin.drive_oauth_login_fmu(
            row,
            88,
            staged,
            otp_state,
            "2026-12-27T21:00:00Z",
            call=fake_rpc,
            cua_call=fake_cua,
            step_interval=1.0,
            now_fn=lambda: clock[0],
            sleep_fn=fake_sleep,
        )
        self.assertEqual(res["status"], "completed")
        self.assertIn("resend", actions)
        self.assertIn("fill_otp", actions)

    def test_direct_fmu_driver_hard_stops_on_captcha_2fa_and_ambiguous_workspace(self):
        class FakeStaged:
            def is_alive(self):
                return True
            def completed(self):
                return False

        cases = [
            ({"state": "account_disabled"}, "account_disabled"),
            ({"state": "captcha", "url": "https://auth.openai.com/challenge"}, "human_verification_required"),
            ({"state": "google_2fa", "url": "https://accounts.google.com/signin/challenge"}, "google_2fa_required"),
            (
                {"state": "workspace_screen", "url": "https://auth.openai.com/workspace", "has_matching_workspace": False, "workspace_count": 3, "has_continue_btn": True},
                "workspace_selection_ambiguous",
            ),
        ]
        row = {"id": "seat-1", "email": "seat@example.test", "workspace_id": "ws-target", "provider": "auth0"}
        for snap, expected in cases:
            with self.subTest(expected=expected):
                with self.assertRaisesRegex(relogin.WorkflowError, f"^{expected}$"):
                    relogin.drive_oauth_login_fmu(
                        row,
                        88,
                        FakeStaged(),
                        relogin.OtpStateStore(None),
                        "2026-12-27T21:00:00Z",
                        cua_call=lambda payload, **_: "PAGE_STATE=" + json.dumps(snap),
                        sleep_fn=lambda *_: None,
                    )

    def test_lock_relogin_rejects_concurrent_holder_and_run_all_invalid_preserves_active_and_paces(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = Path(tmp)
            config_home = home / "qs"
            codex_dir = config_home / "codex"
            codex_home = home / ".codex"
            codex_dir.mkdir(parents=True)
            codex_home.mkdir(parents=True)

            # Verify cross-process relogin.lock rejects concurrent runner immediately when lock_timeout=0.
            with relogin.lock_relogin(config_home, timeout=1.0):
                with self.assertRaisesRegex(relogin.WorkflowError, "^relogin_already_running$"):
                    with relogin.lock_relogin(config_home, timeout=0.0):
                        pass

            # Seed 2 invalid seats (one active marked via auth_status.json, one inactive via health.json reauth_needed)
            # and ZERO healthy seats — direct driver must still work without a helper GPT seat!
            ref1 = "ref-old-1"
            ref2 = "ref-old-2"
            accounts_path = codex_dir / "accounts.json"
            accounts_path.write_text(json.dumps({
                "version": 1,
                "active_account_id": "seat-active",
                "accounts": [
                    {
                        "id": "seat-active",
                        "name": "ActiveSeat",
                        "email": "active@example.test",
                        "auth_mode": "chat_g_p_t",
                        "auth_data": {"type": "chat_g_p_t", "access_token": "old-a1", "refresh_token": ref1, "account_id": "ws-1"},
                    },
                    {
                        "id": "seat-inactive",
                        "name": "InactiveSeat",
                        "email": "inactive@example.test",
                        "auth_mode": "chat_g_p_t",
                        "auth_data": {"type": "chat_g_p_t", "access_token": "old-a2", "refresh_token": ref2, "account_id": "ws-2"},
                    },
                ],
            }), encoding="utf-8")
            (codex_dir / "auth_status.json").write_text(json.dumps({
                "version": 1,
                "accounts": {
                    "seat-active": {
                        "status": "invalid",
                        "reason": "relogin required: token_revoked",
                        "token_hash": relogin.refresh_token_fingerprint(ref1),
                    }
                },
            }), encoding="utf-8")
            (config_home / "health.json").write_text(json.dumps({
                "active": {
                    "InactiveSeat/codex/refresh_failed": {
                        "account_alias": "InactiveSeat",
                        "bucket": "codex",
                        "error_class": "refresh_failed",
                        "state": "reauth_needed",
                    }
                },
                "unread": [],
            }), encoding="utf-8")
            live_auth_path = codex_home / "auth.json"
            live_auth_original = '{"tokens":{"refresh_token":"live-untouched"}}\n'
            live_auth_path.write_text(live_auth_original, encoding="utf-8")

            sleeps = []
            order = []

            class FakeStagedCtx:
                def __init__(self, stage_dir, row_name):
                    self.stage_dir = Path(stage_dir)
                    self.row_name = row_name
                    self.staged_accounts = self.stage_dir / "accounts.json"
                    self.auth_url = "https://auth.openai.com/oauth/authorize?redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fauth%2Fcallback"
                    self.done = False
                def __enter__(self):
                    return self
                def __exit__(self, *args):
                    return False
                def is_alive(self):
                    return not self.done
                def completed(self):
                    return self.done and self.staged_accounts.is_file()
                def wait(self, timeout=30):
                    return 0
                def close(self):
                    pass

            def fake_start_staged(stage_dir, alias_name, **kwargs):
                return FakeStagedCtx(stage_dir, alias_name)

            def fake_drive(row, tab_id, staged, otp_state, initial_since_ts, **kwargs):
                order.append(row["id"])
                if row["id"] == "seat-inactive":
                    raise relogin.WorkflowError("human_verification_required")
                staged.staged_accounts.write_text(json.dumps({
                    "accounts": [{
                        "email": row["email"],
                        "plan_type": "team",
                        "auth_data": {
                            "id_token": "id-new",
                            "access_token": "acc-new",
                            "refresh_token": "ref-new",
                            "account_id": row["workspace_id"],
                        },
                    }]
                }), encoding="utf-8")
                staged.done = True
                return {"status": "completed", "summary": "ok"}

            with patch.dict(os.environ, {"QUOTASWITCH_HOME": str(config_home), "CODEX_HOME": str(codex_home)}, clear=True), \
                 patch.object(relogin, "fetch_usage_rows", return_value=[]), \
                 patch.object(relogin, "match", return_value={"status": "mailbox_matched", "matches": 1}), \
                 patch.object(relogin, "start_staged_codex_login", side_effect=fake_start_staged), \
                 patch.object(relogin, "open_relogin_tab", return_value=101), \
                 patch.object(relogin, "close_relogin_tab"), \
                 patch.object(relogin, "drive_oauth_login_fmu", side_effect=fake_drive), \
                 patch.object(relogin, "verify_renewed_row", return_value={"id": "seat-active", "email": "active@example.test", "alias": "ActiveSeat", "plan": "team", "remaining_percent": 100, "reset_credits": 0}):
                summary = relogin.run_relogin(
                    all_invalid=True,
                    no_activate=True,
                    inter_account_delay=12.0,
                    sleep_fn=sleeps.append,
                )

            self.assertEqual(summary["status"], "partial")
            self.assertEqual(summary["mode"], "all_invalid")
            self.assertEqual(summary["driver"], "direct")
            self.assertTrue(summary["no_activate"])
            self.assertEqual(summary["total"], 2)
            self.assertEqual(summary["recovered_count"], 1)
            self.assertEqual(summary["hard_stopped_count"], 1)
            # Inactive seat runs before active seat; 12s delay between seats.
            self.assertEqual(order, ["seat-inactive", "seat-active"])
            self.assertEqual(sleeps, [12.0])
            self.assertEqual(summary["recovered"][0]["account_id"], "seat-active")
            self.assertEqual(summary["hard_stopped"][0]["account_id"], "seat-inactive")
            self.assertEqual(summary["hard_stopped"][0]["reason"], "human_verification_required")
            # Active account ID and live ~/.codex/auth.json are preserved under --no-activate.
            updated = json.loads(accounts_path.read_text(encoding="utf-8"))
            self.assertEqual(updated["active_account_id"], "seat-active")
            self.assertEqual(live_auth_path.read_text(encoding="utf-8"), live_auth_original)

    def test_direct_fmu_driver_post_otp_grace_waits_for_navigation_without_resend(self):
        clock = [datetime(2026, 12, 27, 21, 0, 5, tzinfo=timezone.utc)]
        mono = [100.0]
        otp_state = relogin.OtpStateStore(None)

        def fake_sleep(sec):
            clock[0] = clock[0] + timedelta(seconds=sec)
            mono[0] += float(sec)

        class FakeStaged:
            def __init__(self):
                self.done = False
            def is_alive(self):
                return not self.done
            def completed(self):
                return self.done

        staged = FakeStaged()
        # Page remains on otp_screen for two 1.5s inspections while navigating after OTP submit,
        # then transitions to callback_complete. Driver must NOT re-poll OTP or click resend.
        page_states = iter([
            {"state": "otp_screen", "url": "https://auth.openai.com/email-verification"},
            {"state": "otp_screen", "url": "https://auth.openai.com/email-verification"},
            {"state": "otp_screen", "url": "https://auth.openai.com/email-verification"},
            {"state": "callback_complete", "url": "http://localhost:1455/auth/callback?code=ok"},
        ])

        fill_calls = []
        resend_calls = []

        def fake_rpc(method, params):
            if method == "match_email_sources":
                return [{}]
            fill_calls.append("otp_rpc")
            return {"code": "654321", "provenance": {"received_at": "2026-12-27T21:00:02Z", "message_id": "msg-once"}}

        def fake_cua(payload, *, log=False, timeout=35):
            code = payload["code"]
            if "PAGE_STATE=" in code:
                snap = next(page_states)
                if snap["state"] == "callback_complete":
                    staged.done = True
                return "PAGE_STATE=" + json.dumps(snap)
            if "RESEND_RESULT=" in code:
                resend_calls.append("resend")
                return 'RESEND_RESULT={"clicked": true, "status": 200, "retry_after": null}'
            fill_calls.append("submit")
            return "submitted"

        row = {"id": "seat-1", "email": "seat@example.test", "workspace_id": "ws-target", "provider": "auth0"}
        res = relogin.drive_oauth_login_fmu(
            row,
            88,
            staged,
            otp_state,
            "2026-12-27T21:00:00Z",
            call=fake_rpc,
            cua_call=fake_cua,
            step_interval=1.5,
            otp_post_submit_grace=15.0,
            now_fn=lambda: clock[0],
            monotonic_fn=lambda: mono[0],
            sleep_fn=fake_sleep,
        )
        self.assertEqual(res["status"], "completed")
        self.assertEqual(fill_calls, ["otp_rpc", "submit"])
        self.assertEqual(resend_calls, [])

    def test_run_relogin_transient_vs_hard_stop_tab_cleanup_and_lock_held(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = Path(tmp)
            config_home = home / "qs"
            codex_dir = config_home / "codex"
            codex_home = home / ".codex"
            codex_dir.mkdir(parents=True)
            codex_home.mkdir(parents=True)

            accounts_path = codex_dir / "accounts.json"
            accounts_path.write_text(json.dumps({
                "version": 1,
                "active_account_id": "",
                "accounts": [
                    {"id": "s-transient", "name": "TransientSeat", "email": "t@example.test", "auth_mode": "chat_g_p_t",
                     "auth_data": {"type": "chat_g_p_t", "access_token": "a1", "refresh_token": "r1", "account_id": "ws-1"}},
                    {"id": "s-mismatch", "name": "MismatchSeat", "email": "m@example.test", "auth_mode": "chat_g_p_t",
                     "auth_data": {"type": "chat_g_p_t", "access_token": "a2", "refresh_token": "r2", "account_id": "ws-2"}},
                    {"id": "s-captcha", "name": "CaptchaSeat", "email": "c@example.test", "auth_mode": "chat_g_p_t",
                     "auth_data": {"type": "chat_g_p_t", "access_token": "a3", "refresh_token": "r3", "account_id": "ws-3"}},
                ],
            }), encoding="utf-8")
            (codex_dir / "auth_status.json").write_text(json.dumps({
                "version": 1,
                "accounts": {
                    "s-transient": {"status": "invalid", "reason": "token_revoked", "token_hash": relogin.refresh_token_fingerprint("r1")},
                    "s-mismatch": {"status": "invalid", "reason": "token_revoked", "token_hash": relogin.refresh_token_fingerprint("r2")},
                    "s-captcha": {"status": "invalid", "reason": "token_revoked", "token_hash": relogin.refresh_token_fingerprint("r3")},
                },
            }), encoding="utf-8")

            next_tab = [200]
            closed_tabs = []

            def fake_open(_url, **_kwargs):
                next_tab[0] += 1
                return next_tab[0]

            class FakeStaged:
                def __init__(self, stage_dir, _name):
                    self.auth_url = "https://auth.openai.com/oauth/authorize"
                    self.staged_accounts = Path(stage_dir) / "accounts.json"
                def __enter__(self):
                    return self
                def __exit__(self, *args):
                    return False
                def is_alive(self):
                    return False
                def completed(self):
                    return False

            def fake_drive(row, *_args, **_kwargs):
                if row["id"] == "s-transient":
                    raise relogin.WorkflowError("broker_timeout")
                if row["id"] == "s-mismatch":
                    raise relogin.WorkflowError("identity_mismatch_email")
                raise relogin.WorkflowError("human_verification_required")

            # Parent holds relogin.lock; lock_held=True must run without deadlocking.
            with relogin.lock_relogin(config_home, timeout=1.0):
                with patch.dict(os.environ, {"QUOTASWITCH_HOME": str(config_home), "CODEX_HOME": str(codex_home)}, clear=True), \
                     patch.object(relogin, "fetch_usage_rows", return_value=[]), \
                     patch.object(relogin, "match", return_value={"status": "mailbox_matched", "matches": 1}), \
                     patch.object(relogin, "start_staged_codex_login", side_effect=FakeStaged), \
                     patch.object(relogin, "open_relogin_tab", side_effect=fake_open), \
                     patch.object(relogin, "close_relogin_tab", side_effect=lambda tab_id, **_: closed_tabs.append(tab_id)), \
                     patch.object(relogin, "drive_oauth_login_fmu", side_effect=fake_drive):
                    summary = relogin.run_relogin(
                        all_invalid=True,
                        no_activate=True,
                        inter_account_delay=0.0,
                        lock_held=True,
                        sleep_fn=lambda *_: None,
                    )

            self.assertEqual(summary["failed_count"], 1)
            self.assertEqual([x["account_id"] for x in summary["failed"]], ["s-transient"])
            self.assertEqual(summary["failed"][0]["chrome_tab_id"], None)
            self.assertEqual(summary["hard_stopped_count"], 2)
            # Sorted by email: c@ (tab 201, captcha kept open), m@ (tab 202, closed), t@ (tab 203, closed).
            self.assertEqual([x["account_id"] for x in summary["hard_stopped"]], ["s-captcha", "s-mismatch"])
            self.assertEqual(closed_tabs, [202, 203])
            captcha_entry = [x for x in summary["hard_stopped"] if x["account_id"] == "s-captcha"][0]
            self.assertEqual(captcha_entry["chrome_tab_id"], 201)

    def test_audit_fixes_reason_missing_token_clear_and_cua_call_passthrough(self):
        # 1. build_relogin_plan reads auth_status_reason from accounts.json and matches missing-token fingerprint.
        accounts_doc = {
            "active_account_id": "",
            "accounts": [{
                "id": "seat-missing",
                "name": "MissingSeat",
                "email": "missing@example.test",
                "auth_mode": "chat_g_p_t",
                "auth_status": "invalid",
                "auth_status_reason": "relogin required: missing refresh token",
                "auth_data": {"type": "chat_g_p_t", "access_token": "old-a", "refresh_token": "", "account_id": "ws-m"},
            }],
        }
        auth_status_doc = {
            "version": 1,
            "accounts": {
                "seat-missing": {
                    "status": "invalid",
                    "reason": "relogin required: missing refresh token",
                    "token_hash": relogin.refresh_token_fingerprint(""),
                }
            },
        }
        self.assertEqual(relogin.refresh_token_fingerprint(""), "missing")
        plan_doc = relogin.build_relogin_plan(accounts_doc, [], auth_status_doc=auth_status_doc)
        self.assertEqual(len(plan_doc["logged_out"]), 1)
        self.assertEqual(plan_doc["logged_out"][0]["auth_reason"], "relogin required: missing refresh token")

        # After an external relogin writes a new refresh token, the old "missing" hash no longer matches.
        accounts_doc_renewed = {
            "active_account_id": "",
            "accounts": [{
                "id": "seat-missing",
                "name": "MissingSeat",
                "email": "missing@example.test",
                "auth_mode": "chat_g_p_t",
                "auth_data": {"type": "chat_g_p_t", "access_token": "new-a", "refresh_token": "ref-new", "account_id": "ws-m"},
            }],
        }
        plan_renewed = relogin.build_relogin_plan(accounts_doc_renewed, [], auth_status_doc=auth_status_doc)
        self.assertEqual(plan_renewed["logged_out"], [])

        # 2. merge_staged_account removes the renewed seat from auth_status.json,
        # and run_relogin passes cua_call through to open_relogin_tab / close_relogin_tab.
        with tempfile.TemporaryDirectory() as tmp:
            home = Path(tmp)
            config_home = home / "qs"
            codex_dir = config_home / "codex"
            codex_home = home / ".codex"
            codex_dir.mkdir(parents=True)
            codex_home.mkdir(parents=True)
            (codex_dir / "accounts.json").write_text(json.dumps(accounts_doc), encoding="utf-8")
            (codex_dir / "auth_status.json").write_text(json.dumps(auth_status_doc), encoding="utf-8")

            cua_codes = []

            def fake_cua(payload, **_kwargs):
                cua_codes.append(payload["code"])
                if "createBrowserTab" in payload["code"]:
                    return "CHROME_TAB_ID=321"
                return "ok"

            class FakeStaged:
                def __init__(self, stage_dir, _name):
                    self.auth_url = "https://auth.openai.com/oauth/authorize"
                    self.staged_accounts = Path(stage_dir) / "accounts.json"
                    self.done = False
                def __enter__(self):
                    return self
                def __exit__(self, *args):
                    return False
                def is_alive(self):
                    return False
                def completed(self):
                    return self.done

            def fake_drive(row, _tab_id, staged, *_args, **_kwargs):
                staged.staged_accounts.write_text(json.dumps({
                    "accounts": [{
                        "email": row["email"],
                        "plan_type": "team",
                        "auth_data": {
                            "id_token": "id-new",
                            "access_token": "acc-new",
                            "refresh_token": "ref-new",
                            "account_id": row["workspace_id"],
                        },
                    }]
                }), encoding="utf-8")
                staged.done = True
                return {"status": "completed", "summary": "ok"}

            with patch.dict(os.environ, {"QUOTASWITCH_HOME": str(config_home), "CODEX_HOME": str(codex_home)}, clear=True), \
                 patch.object(relogin, "fetch_usage_rows", return_value=[]), \
                 patch.object(relogin, "match", return_value={"status": "mailbox_matched", "matches": 1}), \
                 patch.object(relogin, "start_staged_codex_login", side_effect=FakeStaged), \
                 patch.object(relogin, "drive_oauth_login_fmu", side_effect=fake_drive), \
                 patch.object(relogin, "verify_renewed_row", return_value={"id": "seat-missing", "email": "missing@example.test", "alias": "MissingSeat", "plan": "team", "remaining_percent": 100, "reset_credits": 0}):
                summary = relogin.run_relogin(
                    account_query="seat-missing",
                    no_activate=True,
                    cua_call=fake_cua,
                    sleep_fn=lambda *_: None,
                )

            self.assertEqual(summary["status"], "completed")
            self.assertTrue(any("createBrowserTab" in c for c in cua_codes))
            self.assertTrue(any("getTab(321)" in c for c in cua_codes))
            remaining_status = json.loads((codex_dir / "auth_status.json").read_text(encoding="utf-8"))
            self.assertNotIn("seat-missing", remaining_status.get("accounts", {}))


@unittest.skipIf(Broker is None, "Run with installed Agent Autofill Python for broker integration")
class InstalledBrokerTests(unittest.TestCase):
    def setUp(self):
        self.broker = Broker(Store(":memory:", key=b"s" * 32))
        self.broker.add_source("synthetic-mail", "email", "Synthetic")
        self.broker.store.put("connection", "synthetic-mail", {
            "source_id": "synthetic-mail", "kind": "imap", "username": "test@example.test"})
        self.agent = "service:synthetic-relogin"
        self.token = self.broker.create_agent(self.agent)
        self.broker.grant(self.agent, "email.otp", "synthetic-mail", relogin.ORIGIN, relogin.PURPOSE)
        self.now = datetime.now(timezone.utc)
        self.since = (self.now - timedelta(seconds=20)).isoformat()

    def tearDown(self):
        self.broker.store.db.close()

    def call(self, method, params):
        try:
            return _call(self.broker, method, {**params, "agent_id": self.agent, "agent_token": self.token})
        except AuthCodeError as error:
            raise relogin.WorkflowError(error.reason) from None

    def mail(self, sender, age_seconds=5, code="123456", message_id="synthetic-message"):
        self.broker.email["synthetic-mail"] = [EmailMessage(
            message_id, "synthetic-mail", sender, "Login code",
            f"Your verification code is {code}", (self.now - timedelta(seconds=age_seconds)).isoformat())]

    def test_installed_broker_handoff_and_replay_protection(self):
        self.mail("noreply@tm.openai.com")
        self.assertEqual(relogin.otp("test@example.test", self.since, self.call, self.now), {"code": "123456"})
        with self.assertRaisesRegex(relogin.WorkflowError, "otp_consumed"):
            relogin.otp("test@example.test", self.since, self.call, self.now)

    def test_installed_broker_does_not_grab_older_code_before_since(self):
        # Old code from 35s ago must not match a request made 10s ago (old +35s slack used to consume & reject it).
        self.mail("noreply@tm.openai.com", age_seconds=35, code="111111", message_id="older-msg")
        recent_since = (self.now - timedelta(seconds=10)).isoformat()
        with self.assertRaisesRegex(relogin.WorkflowError, "otp_stale"):
            relogin.otp("test@example.test", recent_since, self.call, self.now)

    def test_installed_broker_rejects_wrong_service(self):
        self.mail("noreply@unrelated.example")
        with self.assertRaisesRegex(relogin.WorkflowError, "otp_service_mismatch"):
            relogin.otp("test@example.test", self.since, self.call, self.now)


if __name__ == "__main__":
    unittest.main()
