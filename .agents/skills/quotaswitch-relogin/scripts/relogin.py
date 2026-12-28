#!/usr/bin/env python3
"""Private Quotaswitch backup, recipient-scoped OpenAI OTP handoff, and GPT-delegated relogin runner."""
import argparse
import base64
import binascii
from contextlib import contextmanager
from datetime import datetime, timedelta, timezone
import email.utils
import fcntl
import hashlib
import json
import math
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import time
from urllib.parse import parse_qsl, urlencode, urlparse, urlunparse

ORIGIN = "https://auth.openai.com"
SERVICE = "codex-switcher-relogin"
PURPOSE = "Renew an existing Codex Switcher account login"
# Keep the existing Keychain service and purpose grant pairing after migration.
SAFE_REASONS = {"otp_stale", "otp_service_mismatch", "otp_not_found", "otp_ambiguous", "otp_consumed"}
SAFE_KEYCHAIN_REASONS = {"keychain_timeout", "keychain_unavailable", "keychain_cancelled", "keychain_item_not_found"}
TRANSIENT_BROKER_ERROR_TYPES = {
    "TimeoutError",
    "ConnectionError",
    "ConnectionResetError",
    "ConnectionAbortedError",
    "ConnectionRefusedError",
    "BrokenPipeError",
    "OSError",
    "URLError",
    "SSLError",
    "HTTPException",
    "abort",
}
POLLABLE_OTP_REASONS = {"otp_not_found", "otp_stale", "otp_consumed"}
TRANSIENT_OTP_REASONS = {"broker_timeout", "broker_transient_error"}
LOGGED_OUT_ERRORS = {"refresh_failed", "auth", "missing_auth"}
DEFAULT_HELPER_MODEL = "gpt-6.2-astra"
DEFAULT_AGENT_AUTOFILL = "/opt/homebrew/bin/agent-autofill"
DEFAULT_FMU = "fmu"
DEFAULT_GPT_DELEGATE = "/Users/lfan/Project/agent/scripts/gpt-delegate"
DEFAULT_CALLBACK_PORT = 1455
DEFAULT_WORKER_TIMEOUT_SECONDS = 360
DEFAULT_LOGIN_TIMEOUT_SECONDS = 600
DEFAULT_POST_WORKER_CALLBACK_WAIT_SECONDS = 30
RESEND_COOLDOWN_SECONDS = 60
RESEND_WINDOW_SECONDS = 600
MAX_RESENDS_PER_WINDOW = 2
DEFAULT_RATE_LIMIT_BACKOFF_SECONDS = 120
DEFAULT_INTER_ACCOUNT_DELAY_SECONDS = 3.0
CONSUMED_OTP_RETENTION_SECONDS = 3600
UNHEALTHY_AUTH_STATUSES = frozenset({"invalid", "expired", "transient"})
LEGACY_AUTH_STATUS_KEYS = (
    "auth_status",
    "auth_status_reason",
    "auth_status_code",
    "auth_status_checked_at",
    "auth_status_retry_at",
    "auth_status_failures",
    "auth_status_token_hash",
)


class WorkflowError(Exception):
    def __init__(self, reason, **details):
        super().__init__(reason)
        self.reason = reason
        self.details = details


def timestamp(value):
    try:
        parsed = datetime.fromisoformat(value.replace("Z", "+00:00"))
        if parsed.tzinfo is None:
            raise ValueError()
        return parsed
    except (ValueError, TypeError, AttributeError):
        raise WorkflowError("invalid_timestamp") from None


def parse_broker_response(stdout, returncode):
    try:
        responses = [json.loads(line) for line in (stdout or "").splitlines() if line.strip()]
    except (ValueError, TypeError):
        raise WorkflowError("broker_unavailable") from None
    if returncode or len(responses) != 1 or not isinstance(responses[0], dict) or responses[0].get("id") != 1:
        raise WorkflowError("broker_unavailable")
    response = responses[0]
    if "error" in response:
        err = response["error"]
        if not isinstance(err, dict):
            raise WorkflowError("broker_unavailable")
        reason = err.get("reason")
        if reason in SAFE_REASONS:
            raise WorkflowError(reason)
        err_type = str(err.get("type") or "")
        if err_type == "CredentialStoreError" and reason in SAFE_KEYCHAIN_REASONS:
            raise WorkflowError(reason)
        if err_type in ("IMAPAuthenticationError", "GoogleOAuthError"):
            raise WorkflowError("broker_email_auth_failed")
        if err_type in TRANSIENT_BROKER_ERROR_TYPES:
            raise WorkflowError("broker_transient_error")
        if err_type == "BrokerError":
            msg = str(err.get("message") or "").lower()
            if "recipient is not configured" in msg or "recipient is ambiguous" in msg:
                raise WorkflowError("mailbox_missing_or_ambiguous")
            if "source is unavailable" in msg or "account is not configured" in msg:
                raise WorkflowError("broker_email_source_unavailable")
            if "authentication failed" in msg or "not authorized" in msg or "grant" in msg:
                raise WorkflowError("broker_auth_denied")
        raise WorkflowError("broker_request_failed")
    if "result" not in response:
        raise WorkflowError("broker_unavailable")
    return response["result"]


def rpc(method, params):
    executable = os.environ.get("AGENT_AUTOFILL_BIN") or DEFAULT_AGENT_AUTOFILL
    request = {"jsonrpc": "2.0", "id": 1, "method": method, "params": params}
    try:
        result = subprocess.run(
            [executable, "serve", "--service", SERVICE],
            input=json.dumps(request) + "\n", capture_output=True, text=True,
            timeout=35, check=False,
        )
    except subprocess.TimeoutExpired:
        raise WorkflowError("broker_timeout") from None
    except OSError:
        # Never propagate stderr, provider bodies, or subprocess buffers.
        raise WorkflowError("broker_unavailable") from None
    return parse_broker_response(result.stdout, result.returncode)


def match(recipient, call=rpc):
    rows = call("match_email_sources", {"recipient": recipient})
    if not isinstance(rows, list) or len(rows) != 1:
        raise WorkflowError("mailbox_missing_or_ambiguous")
    return {"status": "mailbox_matched", "matches": 1}


def parse_otp_response(result):
    if not isinstance(result, dict):
        raise WorkflowError("otp_response_rejected")
    prov = result.get("provenance")
    if not isinstance(prov, dict):
        raise WorkflowError("otp_response_rejected")
    try:
        received = timestamp(prov["received_at"])
    except (KeyError, WorkflowError):
        raise WorkflowError("otp_response_rejected") from None
    code = result.get("code")
    if not isinstance(code, str) or not re.fullmatch(r"[0-9]{6}", code):
        raise WorkflowError("otp_response_rejected")
    raw_msg_id = prov.get("message_id")
    message_id = str(raw_msg_id).strip() if isinstance(raw_msg_id, str) and raw_msg_id.strip() else ""
    return code, received, message_id


def otp_code_hash(recipient, code):
    normalized = f"{recipient.strip().lower()}\0{code}".encode("utf-8")
    return hashlib.sha256(normalized).hexdigest()


class OtpStateStore:
    """Private metadata-only store tracking OTP request times, hash-only consumed markers, and resend 429 pacing."""

    def __init__(self, path=None):
        self.path = Path(path) if path is not None else None
        self._mem = {"recipients": {}}

    @contextmanager
    def _locked(self):
        if self.path is None:
            yield self._mem
            return
        self.path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
        lock_path = self.path.with_suffix(".lock")
        fd = os.open(lock_path, os.O_CREAT | os.O_RDWR, 0o600)
        try:
            fcntl.flock(fd, fcntl.LOCK_EX)
            data = self._read_disk()
            before = json.dumps(data, sort_keys=True)
            yield data
            if json.dumps(data, sort_keys=True) != before:
                write_private_json_atomic(self.path, data)
        finally:
            os.close(fd)

    def _read_disk(self):
        if not self.path.is_file():
            return {"recipients": {}}
        raw = json.loads(self.path.read_text(encoding="utf-8"))
        if not isinstance(raw, dict) or not isinstance(raw.get("recipients"), dict):
            return {"recipients": {}}
        return raw

    @staticmethod
    def _entry(data, recipient):
        key = recipient.strip().lower()
        return data.setdefault("recipients", {}).setdefault(key, {})

    @staticmethod
    def _prune_consumed(entry, now):
        cutoff = now - timedelta(seconds=CONSUMED_OTP_RETENTION_SECONDS)
        kept_hashes = []
        for item in entry.get("consumed_code_hashes") or []:
            if isinstance(item, dict) and isinstance(item.get("hash"), str) and isinstance(item.get("at"), str):
                try:
                    if timestamp(item["at"]) >= cutoff:
                        kept_hashes.append(item)
                except WorkflowError:
                    continue
        entry["consumed_code_hashes"] = kept_hashes

        kept_ids = []
        for item in entry.get("consumed_message_ids") or []:
            if isinstance(item, dict) and isinstance(item.get("id"), str) and isinstance(item.get("at"), str):
                try:
                    if timestamp(item["at"]) >= cutoff:
                        kept_ids.append(item)
                except WorkflowError:
                    continue
        entry["consumed_message_ids"] = kept_ids

    @staticmethod
    def _prune_resends(entry, now, window_seconds):
        cutoff = now - timedelta(seconds=window_seconds)
        kept = []
        for item in entry.get("resend_timestamps") or []:
            if isinstance(item, str):
                try:
                    if timestamp(item) >= cutoff:
                        kept.append(item)
                except WorkflowError:
                    continue
        entry["resend_timestamps"] = kept
        return kept

    def record_request(self, recipient, requested_at):
        req_iso = requested_at.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
        with self._locked() as data:
            entry = self._entry(data, recipient)
            prev = entry.get("last_request_at")
            if isinstance(prev, str):
                try:
                    if timestamp(prev) >= requested_at:
                        return
                except WorkflowError:
                    pass
            entry["last_request_at"] = req_iso

    def mark_consumed(self, recipient, code, message_id, now):
        digest = otp_code_hash(recipient, code)
        now_iso = now.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
        with self._locked() as data:
            entry = self._entry(data, recipient)
            self._prune_consumed(entry, now)
            if any(item["hash"] == digest for item in entry["consumed_code_hashes"]):
                return False
            if message_id and any(item["id"] == message_id for item in entry["consumed_message_ids"]):
                return False
            entry["consumed_code_hashes"].append({"hash": digest, "at": now_iso})
            if message_id:
                entry["consumed_message_ids"].append({"id": message_id, "at": now_iso})
            return True

    def resend_status(self, recipient, now, cooldown_seconds=RESEND_COOLDOWN_SECONDS, window_seconds=RESEND_WINDOW_SECONDS):
        with self._locked() as data:
            entry = self._entry(data, recipient)
            resends = self._prune_resends(entry, now, window_seconds)

            retry_remaining = 0.0
            raw_until = entry.get("retry_after_until")
            if isinstance(raw_until, str):
                try:
                    until = timestamp(raw_until)
                    retry_remaining = max(0.0, (until - now).total_seconds())
                except WorkflowError:
                    entry.pop("retry_after_until", None)
                if retry_remaining <= 0:
                    entry.pop("retry_after_until", None)

            latest_send = None
            for field in ("last_request_at", "last_resend_at"):
                raw_ts = entry.get(field)
                if isinstance(raw_ts, str):
                    try:
                        parsed = timestamp(raw_ts)
                        if latest_send is None or parsed > latest_send:
                            latest_send = parsed
                    except WorkflowError:
                        continue
            cooldown_remaining = 0.0
            if latest_send is not None:
                elapsed = (now - latest_send).total_seconds()
                if 0 <= elapsed < cooldown_seconds:
                    cooldown_remaining = cooldown_seconds - elapsed

            return retry_remaining, cooldown_remaining, len(resends)

    def record_resend(self, recipient, requested_at, window_seconds=RESEND_WINDOW_SECONDS):
        req_iso = requested_at.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
        with self._locked() as data:
            entry = self._entry(data, recipient)
            resends = self._prune_resends(entry, requested_at, window_seconds)
            resends.append(req_iso)
            entry["resend_timestamps"] = resends
            entry["last_request_at"] = req_iso
            entry["last_resend_at"] = req_iso
            entry.pop("retry_after_until", None)

    def record_rate_limit(self, recipient, now, retry_after_seconds):
        until = now + timedelta(seconds=max(1, math.ceil(retry_after_seconds)))
        until_iso = until.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
        with self._locked() as data:
            entry = self._entry(data, recipient)
            existing = entry.get("retry_after_until")
            if isinstance(existing, str):
                try:
                    if timestamp(existing) >= until:
                        return
                except WorkflowError:
                    pass
            entry["retry_after_until"] = until_iso


def otp_state_path(home=None):
    _, config_home, _, _ = resolve_paths(home)
    return config_home / "relogin-otp-state.json"


def otp(recipient, since, call=rpc, now=None, state=None):
    # Email Date headers have whole-second precision; a fast same-second code
    # must not be rejected because the browser timestamp has milliseconds.
    requested = timestamp(since)
    started = requested.replace(microsecond=0)
    fixed_now = now
    now = fixed_now or datetime.now(timezone.utc)
    age = (now - requested).total_seconds()
    if not math.isfinite(age) or age < 0 or age > 300:
        raise WorkflowError("request_window_expired_or_not_started")
    match(recipient, call)
    now = fixed_now or datetime.now(timezone.utc)
    age = (now - requested).total_seconds()
    if age < 0 or age > 300:
        raise WorkflowError("request_window_expired_or_not_started")
    result = call("request_auth_code_for_recipient", {
        "recipient": recipient,
        "target_origin": ORIGIN,
        "purpose": PURPOSE,
        "origin_policy": "target-origin",
        "max_age_seconds": min(300, max(1, math.ceil(age) + 1)),
        "wait_seconds": 0,
    })
    code, received, message_id = parse_otp_response(result)
    now = fixed_now or datetime.now(timezone.utc)
    if not 0 <= (now - requested).total_seconds() <= 300:
        raise WorkflowError("request_window_expired_or_not_started")
    if received < started:
        raise WorkflowError("otp_stale")
    if received > now:
        raise WorkflowError("otp_response_rejected")
    if state is not None and not state.mark_consumed(recipient, code, message_id, now):
        raise WorkflowError("otp_consumed")
    # This is the sole sensitive response. Consume it in memory; never log it.
    return {"code": code}


def resolve_paths(home=None):
    home = Path(home) if home else Path.home()
    config_home = Path(os.environ.get("QUOTASWITCH_HOME") or
                       os.environ.get("AGY_AUTH_HOME") or
                       home / "Library/Application Support/quotaswitch")
    override = os.environ.get("CODEX_SWITCHER_HOME")
    accounts = (Path(override) if override else config_home / "codex") / "accounts.json"
    if not override and not (os.environ.get("QUOTASWITCH_HOME") or os.environ.get("AGY_AUTH_HOME")) and not accounts.exists():
        legacy = home / ".codex-switcher/accounts.json"
        if legacy.is_file():
            accounts = legacy
    codex_home = Path(os.environ.get("CODEX_HOME", str(home / ".codex")))
    return home, config_home, accounts, codex_home


def backup(home=None):
    _, config_home, accounts, codex_home = resolve_paths(home)
    if not accounts.is_file():
        raise WorkflowError("codex_accounts_missing")
    parent = config_home / "backups"
    parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    folder = parent / ("relogin-" + datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%S%fZ"))
    folder.mkdir(mode=0o700)
    sources = [(accounts, "accounts.json"), (codex_home / "auth.json", "codex-auth.json")]
    for source, name in sources:
        if source.is_file():
            fd = os.open(folder / name, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
            with os.fdopen(fd, "wb") as out, source.open("rb") as original:
                shutil.copyfileobj(original, out)
    return {"status": "backed_up", "path": str(folder)}


def decode_jwt_claims(token):
    if not token or "." not in token:
        return {}
    parts = token.split(".")
    if len(parts) < 2:
        return {}
    padded = parts[1] + "=" * (-len(parts[1]) % 4)
    try:
        return json.loads(base64.urlsafe_b64decode(padded))
    except (ValueError, binascii.Error, UnicodeDecodeError):
        return {}


def write_private_json_atomic(path, payload):
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    os.chmod(path.parent, 0o700)
    fd, tmp_name = tempfile.mkstemp(prefix=path.name + ".tmp-", dir=str(path.parent))
    try:
        os.fchmod(fd, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            json.dump(payload, handle, indent=2)
            handle.write("\n")
            handle.flush()
            os.fsync(handle.fileno())
        os.replace(tmp_name, path)
    except Exception:
        if os.path.exists(tmp_name):
            os.unlink(tmp_name)
        raise


@contextmanager
def lock_accounts_file(accounts_path):
    lock_path = Path(accounts_path).parent / "accounts.lock"
    lock_path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    fd = os.open(lock_path, os.O_CREAT | os.O_RDWR, 0o600)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX)
        yield
    finally:
        os.close(fd)


def quotaswitch_bin():
    return os.environ.get("QUOTASWITCH_BIN") or shutil.which("quotaswitch") or "/opt/homebrew/bin/quotaswitch"


def fetch_usage_rows(qs_bin=None, env=None):
    exe = qs_bin or quotaswitch_bin()
    res = subprocess.run([exe, "--json", "codex", "usage", "--all"], capture_output=True, text=True, timeout=60, check=False, env=env)
    try:
        doc = json.loads(res.stdout)
        return (doc.get("data") or {}).get("accounts") or []
    except ValueError:
        raise WorkflowError("quotaswitch_usage_unavailable") from None


def match_account_query(meta, query):
    q = (query or "").strip().lower()
    if not q:
        return True
    return q in {
        str(meta.get("id") or "").lower(),
        str(meta.get("email") or "").lower(),
        str(meta.get("name") or "").lower(),
        str(meta.get("alias") or "").lower(),
        str(meta.get("workspace_id") or "").lower(),
    }


def min_remaining_percent(usage_obj):
    if not isinstance(usage_obj, dict):
        return 0
    vals = []
    for key in ("five_hour", "weekly"):
        win = usage_obj.get(key)
        if isinstance(win, dict) and isinstance(win.get("remaining_percent"), (int, float)):
            vals.append(int(win["remaining_percent"]))
    return min(vals) if vals else 0


def build_relogin_plan(accounts_doc, usage_rows, account_query=""):
    active_id = str(accounts_doc.get("active_account_id") or "")
    usage_by_id = {str(r.get("id") or ""): r for r in usage_rows if isinstance(r, dict)}

    healthy_candidates = []
    raw_logged_out = []

    for acct in accounts_doc.get("accounts") or []:
        if acct.get("auth_mode") != "chat_g_p_t":
            continue
        row_id = str(acct.get("id") or "")
        u = usage_by_id.get(row_id, {})
        auth_data = acct.get("auth_data") or {}
        claims = decode_jwt_claims(auth_data.get("id_token") or "")
        auth_claim = claims.get("https://api.openai.com/auth") or {}
        ws_id = str(auth_data.get("account_id") or auth_claim.get("chatgpt_account_id") or "").strip()
        sub = str(claims.get("sub") or "")
        provider = "google-oauth2" if sub.startswith("google-oauth2|") else "auth0"
        email = str(acct.get("email") or claims.get("email") or u.get("email") or "").strip()
        name = str(acct.get("name") or email or row_id).strip()
        alias = str(u.get("alias") or name).strip()
        usage_error = str(u.get("usage_error") or "").strip()
        auth_status = str(u.get("auth_status") or acct.get("auth_status") or "").strip().lower()
        auth_reason = str(u.get("auth_reason") or acct.get("auth_reason") or "").strip()
        rem = min_remaining_percent(u.get("usage"))
        resets = int(((u.get("reset_credits") or {}).get("available_count")) or 0)
        is_active = row_id == active_id or bool(u.get("active"))

        meta = {
            "id": row_id,
            "email": email,
            "name": name,
            "alias": alias,
            "workspace_id": ws_id,
            "provider": provider,
            "active": is_active,
            "plan": str(u.get("plan") or acct.get("plan_type") or ""),
            "usage_error": usage_error,
            "auth_status": auth_status,
            "auth_reason": auth_reason,
            "remaining_percent": rem,
            "reset_credits": resets,
        }
        needs_relogin = (
            auth_status == "invalid"
            or (auth_status not in ("valid", "quota_exhausted", "transient") and usage_error in LOGGED_OUT_ERRORS)
        )
        if not usage_error and auth_status not in UNHEALTHY_AUTH_STATUSES and (rem >= 2 or resets > 0):
            healthy_candidates.append(meta)
        elif needs_relogin and match_account_query(meta, account_query):
            raw_logged_out.append(meta)

    healthy_candidates.sort(key=lambda m: (not m["active"], -m["remaining_percent"], -m["reset_credits"]))
    helper = healthy_candidates[0] if healthy_candidates else None

    # Order inactive rows first grouped by email so multi-workspace accounts share one sign-in session.
    raw_logged_out.sort(key=lambda m: (m["active"], m["email"].lower(), m["id"]))
    seen_emails = set()
    ordered = []
    for item in raw_logged_out:
        email_key = item["email"].lower()
        entry = dict(item)
        entry["prompt_login"] = email_key not in seen_emails
        seen_emails.add(email_key)
        ordered.append(entry)

    return {
        "status": "planned",
        "helper_account": helper,
        "logged_out": ordered,
    }


def plan(account_query="", home=None):
    _, _, accounts_path, _ = resolve_paths(home)
    if not accounts_path.is_file():
        raise WorkflowError("codex_accounts_missing")
    accounts_doc = json.loads(accounts_path.read_text(encoding="utf-8"))
    usage_rows = fetch_usage_rows()
    return build_relogin_plan(accounts_doc, usage_rows, account_query=account_query)


def decorate_authorize_url(auth_url, email, prompt_login):
    parsed = urlparse(auth_url)
    params = dict(parse_qsl(parsed.query, keep_blank_values=True))
    if email:
        params["login_hint"] = email
    if prompt_login:
        params["prompt"] = "login"
    return urlunparse(parsed._replace(query=urlencode(params)))


def cua_stdin(payload, *, log=False, timeout=45):
    cua_bin = os.environ.get("FMU_BIN") or DEFAULT_FMU
    env = dict(os.environ)
    if not log:
        env["FMU_LOG"] = "0"
    res = subprocess.run(
        [cua_bin],
        input=json.dumps(payload),
        capture_output=True,
        text=True,
        timeout=timeout,
        check=False,
        env=env,
    )
    if res.returncode != 0:
        raise WorkflowError("cua_invocation_failed")
    return res.stdout


def open_relogin_tab(auth_url):
    code = (
        f"tab = cua.createBrowserTab('chrome', {auth_url!r}, "
        "{'sessionName': 'quotaswitch-relogin', 'reuseExisting': False}); "
        "f'CHROME_TAB_ID={tab.id}'"
    )
    out = cua_stdin({"code": code, "sessionLabel": "quotaswitch-relogin"}, log=False, timeout=45)
    m = re.search(r"CHROME_TAB_ID=(\d+)", out)
    if m:
        return int(m.group(1))
    raise WorkflowError("browser_tab_open_failed")


def close_relogin_tab(chrome_tab_id):
    code = f"tab = cua.getTab({int(chrome_tab_id)}); tab.close() if tab else None"
    try:
        cua_stdin({"code": code, "sessionLabel": "quotaswitch-relogin"}, log=False, timeout=20)
    except (WorkflowError, subprocess.TimeoutExpired):
        pass


def fill_otp(
    recipient,
    since,
    chrome_tab_id,
    input_target="",
    submit_target="",
    call=rpc,
    cua_call=cua_stdin,
    poll_attempts=10,
    poll_interval=4.0,
    transient_retries=2,
    state=None,
    now_fn=None,
    sleep_fn=time.sleep,
):
    requested = timestamp(since)
    otp_state = state if state is not None else OtpStateStore(None)
    otp_state.record_request(recipient, requested)

    last_reason = "otp_not_found"
    code_val = None
    max_attempts = max(1, int(poll_attempts))
    max_transient = max(0, int(transient_retries))
    transient_count = 0

    for attempt in range(max_attempts):
        try:
            current_now = now_fn() if now_fn is not None else None
            code_val = otp(recipient, since, call=call, now=current_now, state=otp_state)["code"]
            break
        except WorkflowError as exc:
            last_reason = exc.reason
            if last_reason in POLLABLE_OTP_REASONS:
                if attempt + 1 >= max_attempts:
                    raise
                sleep_fn(poll_interval)
                continue
            if last_reason in TRANSIENT_OTP_REASONS:
                transient_count += 1
                if transient_count > max_transient or attempt + 1 >= max_attempts:
                    raise
                sleep_fn(min(poll_interval * transient_count, 8.0))
                continue
            raise
    if not code_val:
        raise WorkflowError(last_reason)

    js_fill = """(() => {
      const code = __CODE__;
      const setNative = (el, val) => {
        el.focus();
        const desc = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value');
        if (desc && desc.set) desc.set.call(el, val);
        else el.value = val;
        el.dispatchEvent(new Event('input', { bubbles: true }));
        el.dispatchEvent(new Event('change', { bubbles: true }));
      };
      const vis = (el) => {
        const r = el.getBoundingClientRect();
        const s = getComputedStyle(el);
        return r.width > 0 && r.height > 0 && s.visibility !== 'hidden' && s.display !== 'none';
      };
      const digits = Array.from(document.querySelectorAll('input[maxlength="1"]')).filter(vis);
      if (digits.length >= 6) {
        for (let i = 0; i < 6; i++) setNative(digits[i], code[i]);
        return 'split';
      }
      const sel = 'input[name="code"], input[autocomplete="one-time-code"], input[inputmode="numeric"], input[type="tel"], input[type="text"]:not([name="email"]):not([type="email"])';
      const single = Array.from(document.querySelectorAll(sel)).find(vis);
      if (!single) return 'missing';
      setNative(single, code);
      return 'single';
    })()""".replace("__CODE__", json.dumps(code_val))

    if input_target:
        fill_stmt = f"tab.fill({input_target!r}, {code_val!r})"
    else:
        fill_stmt = (
            f"mode = tab.eval({js_fill!r}); "
            "assert str(mode).strip('\"') != 'missing', 'otp_input_missing'"
        )
    click_target = submit_target or 'button[type="submit"]'
    repl = (
        f"tab = cua.getTab({int(chrome_tab_id)}); "
        f"{fill_stmt}; "
        f"tab.click({click_target!r}); "
        "'submitted'"
    )
    cua_call({"code": repl, "sessionLabel": "quotaswitch-relogin"}, log=False, timeout=35)
    return {"status": "otp_submitted", "chrome_tab_id": int(chrome_tab_id)}


def parse_retry_after(value, now, default=DEFAULT_RATE_LIMIT_BACKOFF_SECONDS):
    if value is None:
        return default
    raw = str(value).strip()
    if not raw:
        return default
    try:
        seconds = float(raw)
        if not math.isfinite(seconds):
            return default
        return max(0, math.ceil(seconds))
    except ValueError:
        pass
    try:
        target = email.utils.parsedate_to_datetime(raw)
        if target.tzinfo is None:
            target = target.replace(tzinfo=timezone.utc)
        return max(0, math.ceil((target - now).total_seconds()))
    except (TypeError, ValueError, OverflowError):
        return default


def parse_resend_result(output):
    for line in reversed((output or "").splitlines()):
        line = line.strip()
        if "RESEND_RESULT=" not in line:
            continue
        raw = line.split("RESEND_RESULT=", 1)[1].strip()
        try:
            doc = json.loads(raw)
        except ValueError:
            raise WorkflowError("otp_resend_failed") from None
        if not isinstance(doc, dict) or not isinstance(doc.get("clicked"), bool):
            raise WorkflowError("otp_resend_failed")
        status = doc.get("status")
        if status is not None and type(status) is not int:
            raise WorkflowError("otp_resend_failed")
        retry_after = doc.get("retry_after")
        if retry_after is not None and not isinstance(retry_after, (str, int, float)):
            raise WorkflowError("otp_resend_failed")
        return {"clicked": doc["clicked"], "status": status, "retry_after": retry_after}
    raise WorkflowError("otp_resend_failed")


def _build_resend_js(target=""):
    return """(async () => {
      const explicitTarget = __TARGET__;
      const vis = (el) => {
        const r = el.getBoundingClientRect();
        const s = getComputedStyle(el);
        return r.width > 0 && r.height > 0 && s.visibility !== 'hidden' && s.display !== 'none' && !el.disabled;
      };
      let btn = explicitTarget ? document.querySelector(explicitTarget) : null;
      if (!btn || !vis(btn)) {
        const nodes = Array.from(document.querySelectorAll('button, a, [role="button"]')).filter(vis);
        btn = nodes.find((el) => /resend/i.test((el.innerText || el.textContent || '').trim()));
      }
      if (!btn) return JSON.stringify({ clicked: false, status: null, retry_after: null });

      let observed = null;
      const origFetch = window.fetch;
      const xhrProto = window.XMLHttpRequest && window.XMLHttpRequest.prototype;
      const origXhrOpen = xhrProto && xhrProto.open;
      const origXhrSend = xhrProto && xhrProto.send;
      let done;
      const settled = new Promise((resolve) => { done = resolve; });
      const record = (status, retryAfter) => {
        if (observed !== null) return;
        observed = { status, retry_after: retryAfter || null };
        done();
      };
      if (typeof origFetch === 'function') {
        window.fetch = async function(...args) {
          const req = args[0];
          const url = typeof req === 'string' ? req : (req && typeof req.url === 'string' ? req.url : String(req || ''));
          const resp = await origFetch.apply(this, args);
          const respUrl = (resp && resp.url) || '';
          if (url.includes('/api/accounts/email-otp/resend') || respUrl.includes('/api/accounts/email-otp/resend')) {
            record(
              resp.status,
              resp.headers && typeof resp.headers.get === 'function' ? resp.headers.get('retry-after') : null,
            );
          }
          return resp;
        };
      }
      if (xhrProto && typeof origXhrOpen === 'function' && typeof origXhrSend === 'function') {
        xhrProto.open = function(method, url, ...rest) {
          this.__qsResendUrl = typeof url === 'string' ? url : String(url || '');
          return origXhrOpen.apply(this, [method, url, ...rest]);
        };
        xhrProto.send = function(...args) {
          this.addEventListener('loadend', () => {
            const reqUrl = this.__qsResendUrl || this.responseURL || '';
            if (reqUrl.includes('/api/accounts/email-otp/resend') && this.status) {
              record(
                this.status,
                typeof this.getResponseHeader === 'function' ? this.getResponseHeader('retry-after') : null,
              );
            }
          }, { once: true });
          return origXhrSend.apply(this, args);
        };
      }
      let timer;
      try {
        btn.click();
        await Promise.race([settled, new Promise((resolve) => { timer = setTimeout(resolve, 8000); })]);
      } finally {
        clearTimeout(timer);
        if (typeof origFetch === 'function') window.fetch = origFetch;
        if (xhrProto && typeof origXhrOpen === 'function' && typeof origXhrSend === 'function') {
          xhrProto.open = origXhrOpen;
          xhrProto.send = origXhrSend;
        }
      }
      return JSON.stringify({
        clicked: true,
        status: observed ? observed.status : null,
        retry_after: observed ? observed.retry_after : null,
      });
    })()""".replace("__TARGET__", json.dumps(target or ""))


def resend_otp(
    recipient,
    chrome_tab_id,
    target="",
    cua_call=cua_stdin,
    state=None,
    wait=True,
    max_wait=120.0,
    cooldown_seconds=RESEND_COOLDOWN_SECONDS,
    max_resends=MAX_RESENDS_PER_WINDOW,
    window_seconds=RESEND_WINDOW_SECONDS,
    now_fn=None,
    sleep_fn=time.sleep,
):
    otp_state = state if state is not None else OtpStateStore(None)
    get_now = now_fn or (lambda: datetime.now(timezone.utc))
    now = get_now()

    retry_wait, cooldown_wait, resend_count = otp_state.resend_status(
        recipient,
        now,
        cooldown_seconds=cooldown_seconds,
        window_seconds=window_seconds,
    )
    if retry_wait > 0:
        if not wait or retry_wait > max_wait:
            raise WorkflowError("otp_resend_rate_limited", retry_after_seconds=math.ceil(retry_wait))
        sleep_fn(retry_wait)
        now = get_now()
        retry_wait, cooldown_wait, resend_count = otp_state.resend_status(
            recipient,
            now,
            cooldown_seconds=cooldown_seconds,
            window_seconds=window_seconds,
        )
        if retry_wait > 0:
            raise WorkflowError("otp_resend_rate_limited", retry_after_seconds=math.ceil(retry_wait))

    if resend_count >= max_resends:
        raise WorkflowError("otp_resend_limit_reached")

    if cooldown_wait > 0:
        if not wait or cooldown_wait > max_wait:
            raise WorkflowError("otp_resend_cooldown", retry_after_seconds=math.ceil(cooldown_wait))
        sleep_fn(cooldown_wait)
        now = get_now()

    since_dt = now.astimezone(timezone.utc)
    since = since_dt.strftime("%Y-%m-%dT%H:%M:%SZ")
    js_resend = _build_resend_js(target)

    repl = (
        "import json as _json; "
        f"tab = cua.getTab({int(chrome_tab_id)}); "
        f"raw = tab.eval({js_resend!r}); "
        "val = _json.loads(raw) if isinstance(raw, str) else raw; "
        "val = _json.loads(val) if isinstance(val, str) else val; "
        "print('RESEND_RESULT=' + _json.dumps(val))"
    )
    out = cua_call({"code": repl, "sessionLabel": "quotaswitch-relogin"}, log=False, timeout=35)
    parsed = parse_resend_result(out)
    if not parsed["clicked"]:
        raise WorkflowError("otp_resend_button_missing")

    status = parsed["status"]
    if status == 429:
        observed_now = get_now()
        backoff = parse_retry_after(parsed["retry_after"], observed_now)
        if backoff <= 0:
            backoff = DEFAULT_RATE_LIMIT_BACKOFF_SECONDS
        otp_state.record_rate_limit(recipient, observed_now, backoff)
        raise WorkflowError("otp_resend_rate_limited", retry_after_seconds=backoff)
    if status is not None and status >= 400:
        raise WorkflowError("otp_resend_failed")

    otp_state.record_resend(recipient, since_dt, window_seconds=window_seconds)
    return {"status": "otp_resent", "since": since, "chrome_tab_id": int(chrome_tab_id)}


def _drain_stream(stream):
    if stream is None:
        return
    try:
        for _ in stream:
            pass
    except (OSError, ValueError):
        pass


class StagedCodexLogin:
    """Owns the local localhost:1455 OAuth callback subprocess and guarantees cleanup on completion or abort."""

    def __init__(self, proc, staged_accounts, auth_url, redirect_uri):
        self.proc = proc
        self.staged_accounts = Path(staged_accounts)
        self.auth_url = auth_url
        self.redirect_uri = redirect_uri
        self._closed = False
        self._drain_thread = threading.Thread(target=_drain_stream, args=(proc.stdout,), daemon=True)
        self._drain_thread.start()

    def is_alive(self):
        return self.proc.poll() is None

    def completed(self):
        return self.proc.poll() == 0 and self.staged_accounts.is_file()

    def wait(self, timeout=DEFAULT_POST_WORKER_CALLBACK_WAIT_SECONDS):
        return self.proc.wait(timeout=timeout)

    def close(self):
        if self._closed:
            return
        self._closed = True
        try:
            if self.proc.poll() is None:
                self.proc.terminate()
                try:
                    self.proc.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    self.proc.kill()
                    self.proc.wait(timeout=5)
        finally:
            if self.proc.stdout is not None:
                try:
                    self.proc.stdout.close()
                except OSError:
                    pass

    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc, tb):
        self.close()
        return False


LOOPBACK_HOSTS = frozenset({"localhost", "127.0.0.1", "::1"})


def _validate_callback_redirect_uri(auth_url, expected_port=DEFAULT_CALLBACK_PORT):
    try:
        params = dict(parse_qsl(urlparse(auth_url).query, keep_blank_values=True))
        redirect_uri = params.get("redirect_uri") or ""
        parsed = urlparse(redirect_uri)
        port = parsed.port
    except ValueError as error:
        raise WorkflowError("oauth_authorize_url_unavailable") from error
    host = (parsed.hostname or "").lower()
    if parsed.scheme != "http" or host not in LOOPBACK_HOSTS or parsed.path != "/auth/callback":
        raise WorkflowError("oauth_authorize_url_unavailable")
    if expected_port is not None and port != expected_port:
        raise WorkflowError("oauth_callback_port_busy")
    return redirect_uri


def start_staged_codex_login(
    stage_dir,
    alias_name,
    *,
    login_timeout=DEFAULT_LOGIN_TIMEOUT_SECONDS,
    expected_port=DEFAULT_CALLBACK_PORT,
    startup_timeout=15.0,
):
    qs_home = Path(stage_dir) / "qs"
    cx_home = Path(stage_dir) / "codex"
    qs_home.mkdir(parents=True, exist_ok=True, mode=0o700)
    cx_home.mkdir(parents=True, exist_ok=True, mode=0o700)
    env = dict(os.environ)
    env["QUOTASWITCH_HOME"] = str(qs_home)
    env["CODEX_HOME"] = str(cx_home)
    env.pop("CODEX_SWITCHER_HOME", None)
    env.pop("AGY_AUTH_HOME", None)
    env["QUOTASWITCH_NO_UPDATE_CHECK"] = "1"

    cmd = [
        quotaswitch_bin(),
        "codex",
        "login",
        "--no-activate",
        "--no-browser",
        "--timeout",
        f"{int(login_timeout)}s",
    ]
    if alias_name:
        cmd.extend(["--alias", alias_name])
    proc = subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True, env=env)
    try:
        auth_url = ""
        url_ready = threading.Event()

        def _read_until_url():
            nonlocal auth_url
            if proc.stdout is None:
                url_ready.set()
                return
            for line in proc.stdout:
                m = re.search(r"(https?://[^\s]+/oauth/authorize\?[^\s]+)", line)
                if m:
                    auth_url = m.group(1).strip()
                    url_ready.set()
                    return
            url_ready.set()

        reader = threading.Thread(target=_read_until_url, daemon=True)
        reader.start()
        url_ready.wait(timeout=startup_timeout)

        if not auth_url:
            raise WorkflowError("oauth_authorize_url_unavailable")
        redirect_uri = _validate_callback_redirect_uri(auth_url, expected_port=expected_port)
        return StagedCodexLogin(proc, qs_home / "codex" / "accounts.json", auth_url, redirect_uri)
    except BaseException:
        _terminate_process(proc)
        raise


def _terminate_process(proc):
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=5)
    for stream in (proc.stdout, proc.stderr, proc.stdin):
        if stream is not None:
            try:
                stream.close()
            except OSError:
                pass


def build_worker_goal(row, chrome_tab_id, script_path, initial_since_ts):
    email = row["email"]
    ws_id = row["workspace_id"]
    provider = row["provider"]
    prompt_login = bool(row.get("prompt_login", True))
    return f"""Complete OpenAI Codex OAuth re-login in existing Chrome tab `chromeTabId={chrome_tab_id}` (attach via `tab = cua.getTab({chrome_tab_id})`).
Target account:
- Email: `{email}`
- Auth provider: `{provider}`
- Required workspace ID (`auth_data.account_id`): `{ws_id}`
- Fresh account switch (`prompt_login`): `{prompt_login}`
- Tab-open UTC timestamp (`initial_since_ts`): `{initial_since_ts}`

Execution steps:
1. Attach via Python REPL `tab = cua.getTab({chrome_tab_id})` and inspect the page. Do NOT open extra tabs, and always return `tabs_done: false` so the parent script closes `chromeTabId={chrome_tab_id}` after verifying the OAuth callback.
2. If the tab already shows `"Codex sign-in complete"` or `localhost` `/auth/callback`, return `status: "completed"` immediately.
3. Verify identity safety: if the page is signed into a DIFFERENT email than `{email}`, click Log out / Switch account / Use another account first — never authorize the wrong email or workspace.
4. Authenticate `{email}`:
   - If `{provider}` is `"google-oauth2"`: click `"Continue with Google"`, choose `{email}` in Google's account chooser, and proceed to workspace selection. If Google demands 2FA/passkey/CAPTCHA that cannot be satisfied automatically, select the tab on Chrome's strip via `cua.getApp("Google Chrome")` and return `status: "blocked"`.
   - If `{provider}` is `"auth0"`:
     a) If the tab ALREADY landed on `"Check your inbox"` / `email-verification` for `{email}` (because `login_hint` triggered an OTP when the tab opened at `{initial_since_ts}`), immediately run in shell:
        `python3 {json.dumps(str(script_path))} fill-otp --recipient {json.dumps(email)} --since {json.dumps(initial_since_ts)} --chrome-tab-id {chrome_tab_id}`
     b) Otherwise, if on the sign-in / email screen, ensure `{email}` is entered in the email input, capture a fresh UTC timestamp (`date -u +"%Y-%m-%dT%H:%M:%SZ"`) right before clicking `"Continue"`. If a password screen appears instead of a 6-digit email verification code screen, click `"Log in with a one-time code"` / `"Continue with email"` / `"Email me a one-time code"` (capturing a fresh UTC timestamp right before clicking it), then run `fill-otp` with that fresh `--since` timestamp once the 6-digit code input is visible.
     c) If `fill-otp` returns `otp_not_found`, `otp_stale`, or `otp_consumed` on `"Check your inbox"`, NEVER click `"Resend email"` directly in CUA. Instead run:
        `python3 {json.dumps(str(script_path))} resend-otp --recipient {json.dumps(email)} --chrome-tab-id {chrome_tab_id}`
        which enforces the OpenAI resend cooldown and honors HTTP 429 / `Retry-After`. If `resend-otp` succeeds, run `fill-otp` one more time using the exact `since` timestamp returned by `resend-otp`. If `resend-otp` returns `otp_resend_rate_limited` or `otp_resend_limit_reached`, STOP immediately and return `status: "blocked"`.
        (Never print or echo OTP codes; `fill-otp` retrieves the code from `agent-autofill` in memory and submits it directly into `chromeTabId={chrome_tab_id}`.)
5. Workspace selection (`{ws_id}`):
   - Inspect `tab.diff()` after authentication. When workspace options appear, inspect radio/button/form values in DOM via `tab.eval(...)` (`input[type="radio"]`, `input[name*="workspace"]`, `[value]`, `[data-*]`) and click/select the exact option matching `{ws_id}`, then click `"Continue"`.
   - If only a single workspace confirmation `"Continue"` button is shown with no multi-workspace options, click `"Continue"`.
   - If multiple workspaces appear and none matches `{ws_id}` in DOM values/attributes, return `status: "blocked"` instead of guessing by display name.
6. Wait until `"Codex sign-in complete"` (or `localhost` `/auth/callback`) renders, then return `status: "completed"`, `tabs_done: false`, and a one-line factual summary."""


@contextmanager
def helper_codex_env(accounts_doc, helper_meta, codex_home):
    config_toml = Path(codex_home) / "config.toml"
    live_auth = Path(codex_home) / "auth.json"
    cfg_text = config_toml.read_text(encoding="utf-8", errors="replace") if config_toml.is_file() else ""
    pooled = "/quotaswitch/codex" in cfg_text and live_auth.is_file()
    if pooled:
        yield dict(os.environ)
        return

    helper_acct = next((a for a in (accounts_doc.get("accounts") or []) if a.get("id") == helper_meta["id"]), None)
    if not helper_acct:
        raise WorkflowError("helper_account_missing")
    auth_data = helper_acct.get("auth_data") or {}
    with tempfile.TemporaryDirectory(prefix="qs-helper-codex-") as tmp:
        tmp_path = Path(tmp)
        os.chmod(tmp_path, 0o700)
        if cfg_text:
            filtered = "\n".join(
                line for line in cfg_text.splitlines()
                if "/quotaswitch/codex" not in line
            ) + "\n"
            write_private_json_or_text(tmp_path / "config.toml", filtered)
        auth_doc = {
            "tokens": {
                "id_token": auth_data.get("id_token") or "",
                "access_token": auth_data.get("access_token") or "",
                "refresh_token": auth_data.get("refresh_token") or "",
                "account_id": auth_data.get("account_id"),
            },
            "last_refresh": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        }
        write_private_json_atomic(tmp_path / "auth.json", auth_doc)
        env = dict(os.environ)
        env["CODEX_HOME"] = str(tmp_path)
        yield env


def write_private_json_or_text(path, text):
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as handle:
        handle.write(text)


def merge_staged_account(accounts_path, codex_home, row, staged_accounts_path):
    if not Path(staged_accounts_path).is_file():
        raise WorkflowError("staged_login_missing")
    staged_doc = json.loads(Path(staged_accounts_path).read_text(encoding="utf-8"))
    staged_list = staged_doc.get("accounts") or []
    if len(staged_list) != 1:
        raise WorkflowError("staged_login_unexpected_count")
    fresh = staged_list[0]
    fresh_auth = fresh.get("auth_data") or {}
    fresh_claims = decode_jwt_claims(fresh_auth.get("id_token") or "")
    fresh_auth_claim = fresh_claims.get("https://api.openai.com/auth") or {}
    fresh_email = str(fresh.get("email") or fresh_claims.get("email") or "").strip()
    fresh_ws = str(fresh_auth.get("account_id") or fresh_auth_claim.get("chatgpt_account_id") or "").strip()

    if row["email"] and fresh_email.lower() != row["email"].lower():
        raise WorkflowError("identity_mismatch_email")
    if row["workspace_id"] and fresh_ws != row["workspace_id"]:
        raise WorkflowError("identity_mismatch_workspace")
    if not fresh_auth.get("access_token") or not fresh_auth.get("refresh_token"):
        raise WorkflowError("staged_tokens_incomplete")

    now_iso = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    with lock_accounts_file(accounts_path):
        live_doc = json.loads(Path(accounts_path).read_text(encoding="utf-8"))
        matched = False
        for acct in live_doc.get("accounts") or []:
            if acct.get("id") == row["id"]:
                acct["auth_mode"] = "chat_g_p_t"
                acct["auth_data"] = {
                    "type": "chat_g_p_t",
                    "id_token": fresh_auth.get("id_token") or "",
                    "access_token": fresh_auth["access_token"],
                    "refresh_token": fresh_auth["refresh_token"],
                    "account_id": fresh_ws or fresh_auth.get("account_id"),
                }
                if fresh_email:
                    acct["email"] = fresh_email
                if fresh.get("plan_type"):
                    acct["plan_type"] = fresh["plan_type"]
                if fresh.get("subscription_expires_at"):
                    acct["subscription_expires_at"] = fresh["subscription_expires_at"]
                acct["last_refresh"] = now_iso
                for key in LEGACY_AUTH_STATUS_KEYS:
                    acct.pop(key, None)
                matched = True
                break
        if not matched:
            raise WorkflowError("target_row_missing")
        write_private_json_atomic(accounts_path, live_doc)

        if row.get("active"):
            live_auth_doc = {
                "tokens": {
                    "id_token": fresh_auth.get("id_token") or "",
                    "access_token": fresh_auth["access_token"],
                    "refresh_token": fresh_auth["refresh_token"],
                    "account_id": fresh_ws or fresh_auth.get("account_id"),
                },
                "last_refresh": now_iso,
            }
            write_private_json_atomic(Path(codex_home) / "auth.json", live_auth_doc)


def _parse_worker_output(raw, returncode):
    raw = (raw or "").strip()
    if not raw:
        return {"status": "blocked", "summary": "empty worker output", "data": f"exit={returncode}"}
    for line in reversed(raw.splitlines()):
        line = line.strip()
        if line.startswith("{"):
            try:
                return json.loads(line)
            except ValueError:
                continue
    try:
        return json.loads(raw)
    except ValueError:
        return {"status": "blocked", "summary": raw[:200], "data": f"exit={returncode}"}


def delegate_cua_login(
    goal,
    model,
    env,
    *,
    staged=None,
    timeout=DEFAULT_WORKER_TIMEOUT_SECONDS + 30,
    poll_interval=0.5,
):
    delegate_bin = os.environ.get("GPT_DELEGATE_BIN") or DEFAULT_GPT_DELEGATE
    cmd = [
        "python3",
        delegate_bin,
        "cua",
        "--logged-in",
        "--label",
        "quotaswitch-relogin",
        "--timeout",
        str(DEFAULT_WORKER_TIMEOUT_SECONDS),
        "-m",
        model or DEFAULT_HELPER_MODEL,
        "--json",
    ]
    worker = subprocess.Popen(
        cmd,
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL,
        text=True,
        env=env,
    )
    chunks = []

    def _collect_stdout():
        if worker.stdout is None:
            return
        try:
            chunks.append(worker.stdout.read())
        except (OSError, ValueError):
            pass

    reader = threading.Thread(target=_collect_stdout, daemon=True)
    reader.start()

    try:
        if worker.stdin is not None:
            try:
                worker.stdin.write(goal)
                worker.stdin.close()
            except BrokenPipeError:
                pass

        deadline = time.monotonic() + float(timeout)
        while worker.poll() is None:
            if staged is not None and not staged.is_alive():
                if staged.completed():
                    try:
                        worker.wait(timeout=10)
                    except subprocess.TimeoutExpired:
                        _terminate_process(worker)
                    reader.join(timeout=2)
                    parsed = _parse_worker_output("".join(chunks), worker.returncode)
                    if parsed.get("status") == "completed":
                        return parsed
                    return {"status": "completed", "summary": "oauth callback completed"}
                _terminate_process(worker)
                raise WorkflowError("oauth_callback_listener_exited_early")
            if time.monotonic() >= deadline:
                _terminate_process(worker)
                return {"status": "blocked", "summary": "worker_timeout", "data": "timeout"}
            time.sleep(poll_interval)

        reader.join(timeout=2)
        return _parse_worker_output("".join(chunks), worker.returncode)
    finally:
        _terminate_process(worker)


def verify_renewed_row(row_id):
    res = subprocess.run(
        [quotaswitch_bin(), "--json", "codex", "usage", row_id],
        capture_output=True,
        text=True,
        timeout=45,
        check=False,
    )
    if res.returncode != 0:
        raise WorkflowError("post_login_usage_failed")
    doc = json.loads(res.stdout)
    rows = ((doc.get("data") or {}).get("accounts")) or []
    if len(rows) != 1 or rows[0].get("usage_error"):
        raise WorkflowError("post_login_still_unhealthy")
    auth_status = str(rows[0].get("auth_status") or "").strip().lower()
    if auth_status in UNHEALTHY_AUTH_STATUSES:
        raise WorkflowError("post_login_still_unhealthy")
    u = rows[0].get("usage") or {}
    return {
        "id": row_id,
        "email": rows[0].get("email"),
        "alias": rows[0].get("alias"),
        "plan": rows[0].get("plan"),
        "remaining_percent": min_remaining_percent(u),
        "reset_credits": int(((rows[0].get("reset_credits") or {}).get("available_count")) or 0),
    }


def pace_before_account(
    index,
    row,
    otp_state,
    *,
    inter_account_delay=DEFAULT_INTER_ACCOUNT_DELAY_SECONDS,
    max_rate_limit_wait=DEFAULT_RATE_LIMIT_BACKOFF_SECONDS,
    now_fn=None,
    sleep_fn=time.sleep,
):
    if index > 0 and inter_account_delay and inter_account_delay > 0:
        sleep_fn(float(inter_account_delay))
    if row.get("provider") == "auth0" and otp_state is not None and row.get("email"):
        get_now = now_fn or (lambda: datetime.now(timezone.utc))
        retry_wait, _, _ = otp_state.resend_status(row["email"], get_now())
        if retry_wait > 0:
            if retry_wait > max_rate_limit_wait:
                raise WorkflowError("otp_resend_rate_limited", retry_after_seconds=math.ceil(retry_wait))
            sleep_fn(retry_wait)


def run_relogin(
    account_query="",
    model=DEFAULT_HELPER_MODEL,
    dry_run=False,
    home=None,
    inter_account_delay=DEFAULT_INTER_ACCOUNT_DELAY_SECONDS,
    sleep_fn=time.sleep,
):
    _, config_home, accounts_path, codex_home = resolve_paths(home)
    if not accounts_path.is_file():
        raise WorkflowError("codex_accounts_missing")
    accounts_doc = json.loads(accounts_path.read_text(encoding="utf-8"))
    usage_rows = fetch_usage_rows()
    plan_data = build_relogin_plan(accounts_doc, usage_rows, account_query=account_query)
    if dry_run or not plan_data["logged_out"]:
        return {
            "status": "dry_run" if dry_run else "completed",
            "helper_account": plan_data["helper_account"],
            "logged_out": plan_data["logged_out"],
            "renewed": [],
            "blocked": [],
        }
    helper = plan_data["helper_account"]
    if not helper:
        raise WorkflowError("no_logged_in_gpt_account")

    bkp = backup(home)
    otp_state = OtpStateStore(otp_state_path(home))
    checkpoint_path = config_home / "relogin-checkpoint.json"
    checkpoint = {
        "started_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "backup_path": bkp["path"],
        "helper_account_id": helper["id"],
        "helper_email": helper["email"],
        "helper_model": model,
        "rows": {
            r["id"]: {
                "email": r["email"],
                "workspace_id": r["workspace_id"],
                "status": "pending",
            }
            for r in plan_data["logged_out"]
        },
    }
    write_private_json_atomic(checkpoint_path, checkpoint)

    renewed = []
    blocked = []
    script_path = Path(__file__).resolve()

    with helper_codex_env(accounts_doc, helper, codex_home) as worker_env:
        for idx, row in enumerate(plan_data["logged_out"]):
            row_id = row["id"]
            tab_id = None
            try:
                pace_before_account(
                    idx,
                    row,
                    otp_state,
                    inter_account_delay=inter_account_delay,
                    sleep_fn=sleep_fn,
                )
                if row["provider"] == "auth0":
                    match(row["email"])
                with tempfile.TemporaryDirectory(prefix="qs-relogin-stage-") as stage_dir:
                    os.chmod(stage_dir, 0o700)
                    with start_staged_codex_login(stage_dir, row["name"]) as staged:
                        decorated_url = decorate_authorize_url(staged.auth_url, row["email"], row["prompt_login"])
                        opened_at = datetime.now(timezone.utc)
                        initial_since_ts = opened_at.strftime("%Y-%m-%dT%H:%M:%SZ")
                        if row["provider"] == "auth0":
                            otp_state.record_request(row["email"], opened_at)
                        tab_id = open_relogin_tab(decorated_url)
                        checkpoint["rows"][row_id]["chrome_tab_id"] = tab_id
                        checkpoint["rows"][row_id]["status"] = "in_progress"
                        write_private_json_atomic(checkpoint_path, checkpoint)

                        goal = build_worker_goal(row, tab_id, script_path, initial_since_ts)
                        worker_res = delegate_cua_login(goal, model, worker_env, staged=staged)

                        # Wait briefly for callback server to finish exchanging the PKCE code.
                        if staged.is_alive():
                            try:
                                staged.wait(timeout=DEFAULT_POST_WORKER_CALLBACK_WAIT_SECONDS)
                            except subprocess.TimeoutExpired:
                                staged.close()

                        if not staged.completed():
                            reason = worker_res.get("summary") or worker_res.get("data") or "login_callback_not_completed"
                            raise WorkflowError(f"worker_{worker_res.get('status', 'blocked')}:{reason[:160]}")

                        merge_staged_account(accounts_path, codex_home, row, staged.staged_accounts)
                    verified = verify_renewed_row(row_id)
                    close_relogin_tab(tab_id)
                    tab_id = None
                    checkpoint["rows"][row_id]["status"] = "completed"
                    checkpoint["rows"][row_id].pop("chrome_tab_id", None)
                    write_private_json_atomic(checkpoint_path, checkpoint)
                    renewed.append(verified)
            except WorkflowError as exc:
                reason = exc.reason
                checkpoint["rows"][row_id]["status"] = "blocked"
                checkpoint["rows"][row_id]["reason"] = reason
                write_private_json_atomic(checkpoint_path, checkpoint)
                blocked.append({
                    "id": row_id,
                    "email": row["email"],
                    "workspace_id": row["workspace_id"],
                    "chrome_tab_id": tab_id,
                    "reason": reason,
                })

    status = "completed" if not blocked else ("partial" if renewed else "blocked")
    checkpoint["finished_at"] = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    checkpoint["status"] = status
    write_private_json_atomic(checkpoint_path, checkpoint)
    return {
        "status": status,
        "backup_path": bkp["path"],
        "helper_account": {
            "id": helper["id"],
            "email": helper["email"],
            "alias": helper["alias"],
            "model": model,
        },
        "renewed": renewed,
        "blocked": blocked,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    sub.add_parser("backup")
    lookup = sub.add_parser("match")
    lookup.add_argument("--recipient", required=True)
    code = sub.add_parser("otp", help="Sensitive JSON response: capture in memory, never print to chat/logs")
    code.add_argument("--recipient", required=True)
    code.add_argument("--since", required=True, help="UTC timestamp captured immediately before requesting the code")

    fill = sub.add_parser("fill-otp", help="Fetch recipient OTP in memory and submit directly into a Chrome tab without printing digits")
    fill.add_argument("--recipient", required=True)
    fill.add_argument("--since", required=True)
    fill.add_argument("--chrome-tab-id", type=int, required=True)
    fill.add_argument("--input-target", default="")
    fill.add_argument("--submit-target", default="")

    resend = sub.add_parser("resend-otp", help="Trigger OpenAI OTP resend with cooldown, cap, and HTTP 429 / Retry-After handling")
    resend.add_argument("--recipient", required=True)
    resend.add_argument("--chrome-tab-id", type=int, required=True)
    resend.add_argument("--target", default="")
    resend.add_argument("--no-wait", action="store_true", help="Fail fast instead of sleeping for an active cooldown")

    plan_cmd = sub.add_parser("plan", help="Inspect logged-out GPT accounts and the still-logged-in helper GPT account")
    plan_cmd.add_argument("--account", default="", help="Optional filter by account id, email, alias, or workspace id")

    run_cmd = sub.add_parser("run", help="Re-login logged-out GPT accounts using the still-logged-in GPT account model")
    run_cmd.add_argument("--account", default="", help="Optional filter by account id, email, alias, or workspace id")
    run_cmd.add_argument("--model", default=DEFAULT_HELPER_MODEL, help="GPT model on the logged-in seat (default: gpt-6.2-astra)")
    run_cmd.add_argument("--dry-run", action="store_true")

    args = parser.parse_args()
    try:
        if args.command == "backup":
            result = backup()
        elif args.command == "match":
            result = match(args.recipient)
        elif args.command == "otp":
            if sys.stdout.isatty():
                raise WorkflowError("otp_requires_in_memory_capture")
            result = otp(args.recipient, args.since, state=OtpStateStore(otp_state_path()))
        elif args.command == "fill-otp":
            result = fill_otp(
                args.recipient,
                args.since,
                args.chrome_tab_id,
                input_target=args.input_target,
                submit_target=args.submit_target,
                state=OtpStateStore(otp_state_path()),
            )
        elif args.command == "resend-otp":
            result = resend_otp(
                args.recipient,
                args.chrome_tab_id,
                target=args.target,
                state=OtpStateStore(otp_state_path()),
                wait=not args.no_wait,
            )
        elif args.command == "plan":
            result = plan(account_query=args.account)
        else:
            result = run_relogin(account_query=args.account, model=args.model, dry_run=args.dry_run)
        print(json.dumps(result))
        return 0 if result.get("status") != "blocked" else 1
    except WorkflowError as error:
        payload = {"status": "blocked", "reason": error.reason}
        payload.update(error.details)
        print(json.dumps(payload))
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
