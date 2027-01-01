#!/usr/bin/env python3
"""Private Quotaswitch backup, recipient-scoped OpenAI OTP handoff, and direct/batch FMU relogin runner."""
import argparse
import base64
import binascii
from contextlib import contextmanager, nullcontext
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
DEFAULT_DRIVER = "direct"
DEFAULT_AGENT_AUTOFILL = "/opt/homebrew/bin/agent-autofill"
DEFAULT_FMU = "fmu"
DEFAULT_GPT_DELEGATE = "/Users/lfan/Project/agent/scripts/gpt-delegate"
DEFAULT_CALLBACK_PORT = 1455
DEFAULT_WORKER_TIMEOUT_SECONDS = 360
DEFAULT_DRIVER_TIMEOUT_SECONDS = 240
DEFAULT_DRIVER_STEP_INTERVAL_SECONDS = 1.5
DEFAULT_OTP_POST_SUBMIT_GRACE_SECONDS = 15.0
DEFAULT_LOGIN_TIMEOUT_SECONDS = 600
HARD_STOP_REASONS = frozenset({
    "account_disabled",
    "human_verification_required",
    "google_2fa_required",
    "password_required",
    "workspace_selection_ambiguous",
    "google_account_not_in_chooser",
    "otp_resend_limit_reached",
    "otp_resend_rate_limited",
    "mailbox_missing_or_ambiguous",
    "broker_email_auth_failed",
    "broker_auth_denied",
    "keychain_cancelled",
    "keychain_item_not_found",
    "unsupported_auth_method",
})
KEEP_TAB_OPEN_REASONS = frozenset({
    "human_verification_required",
    "google_2fa_required",
    "password_required",
    "workspace_selection_ambiguous",
    "google_account_not_in_chooser",
})
DEFAULT_POST_WORKER_CALLBACK_WAIT_SECONDS = 30
DEFAULT_LOCK_TIMEOUT_SECONDS = 30.0
RESEND_COOLDOWN_SECONDS = 60
RESEND_WINDOW_SECONDS = 600
MAX_RESENDS_PER_WINDOW = 2
DEFAULT_RATE_LIMIT_BACKOFF_SECONDS = 120
DEFAULT_INTER_ACCOUNT_DELAY_SECONDS = 12.0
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


@contextmanager
def lock_relogin(config_home, timeout=DEFAULT_LOCK_TIMEOUT_SECONDS, poll_interval=0.2, sleep_fn=time.sleep):
    """Cross-process exclusive lock preventing concurrent Chrome/localhost:1455 collisions."""
    lock_path = Path(config_home) / "relogin.lock"
    lock_path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    fd = os.open(lock_path, os.O_CREAT | os.O_RDWR, 0o600)
    acquired = False
    try:
        deadline = time.monotonic() + max(0.0, float(timeout))
        while True:
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                acquired = True
                break
            except BlockingIOError:
                if time.monotonic() >= deadline:
                    raise WorkflowError("relogin_already_running") from None
                sleep_fn(min(poll_interval, max(0.01, deadline - time.monotonic())))
        yield lock_path
    finally:
        if acquired:
            try:
                fcntl.flock(fd, fcntl.LOCK_UN)
            except OSError:
                pass
        os.close(fd)


MISSING_REFRESH_TOKEN_FINGERPRINT = "missing"


def refresh_token_fingerprint(refresh_token):
    trimmed = str(refresh_token or "").strip()
    if not trimmed:
        return MISSING_REFRESH_TOKEN_FINGERPRINT
    return hashlib.sha256(trimmed.encode("utf-8")).hexdigest()[:32]


def safe_health_alias(name, account_id):
    raw = str(name or "").strip()
    if not raw or "@" in raw:
        return str(account_id or "").strip()
    return raw


def load_local_invalid_state(accounts_path, config_home):
    auth_status_doc = {}
    auth_status_path = Path(accounts_path).parent / "auth_status.json"
    if auth_status_path.is_file():
        try:
            parsed = json.loads(auth_status_path.read_text(encoding="utf-8"))
            if isinstance(parsed, dict):
                auth_status_doc = parsed
        except ValueError:
            pass

    health_doc = {}
    health_path = Path(config_home) / "health.json"
    if health_path.is_file():
        try:
            parsed = json.loads(health_path.read_text(encoding="utf-8"))
            if isinstance(parsed, dict):
                health_doc = parsed
        except ValueError:
            pass

    return auth_status_doc, health_doc


def quotaswitch_bin():
    binary = os.environ.get("QUOTASWITCH_BIN") or shutil.which("quotaswitch")
    if not binary:
        raise WorkflowError("quotaswitch_unavailable")
    return binary


def fetch_usage_rows(qs_bin=None, env=None, account_query=""):
    exe = qs_bin or quotaswitch_bin()
    cmd = [exe, "--json", "account", "usage", "--provider", "codex"]
    if str(account_query or "").strip():
        cmd.append(str(account_query).strip())
    else:
        cmd.append("--all")
    res = subprocess.run(cmd, capture_output=True, text=True, timeout=60, check=False, env=env)
    if res.returncode:
        raise WorkflowError("quotaswitch_usage_unavailable")
    try:
        rows = json.loads(res.stdout)["data"]["accounts"]
        if not isinstance(rows, list):
            raise WorkflowError("quotaswitch_usage_unavailable")
        return rows
    except (ValueError, KeyError, TypeError):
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


def build_relogin_plan(accounts_doc, usage_rows, account_query="", auth_status_doc=None, health_doc=None):
    active_id = str(accounts_doc.get("active_account_id") or "")
    usage_by_id = {str(r.get("id") or ""): r for r in (usage_rows or []) if isinstance(r, dict)}
    auth_status_by_id = {}
    if isinstance(auth_status_doc, dict) and isinstance(auth_status_doc.get("accounts"), dict):
        auth_status_by_id = auth_status_doc["accounts"]
    active_health = {}
    if isinstance(health_doc, dict) and isinstance(health_doc.get("active"), dict):
        active_health = health_doc["active"]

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
        auth_reason = str(u.get("auth_reason") or acct.get("auth_status_reason") or acct.get("auth_reason") or "").strip()

        # Merge persisted auth_status.json when matching current refresh token hash.
        rec = auth_status_by_id.get(row_id)
        if isinstance(rec, dict) and not u.get("auth_status"):
            rec_hash = str(rec.get("token_hash") or "").strip()
            cur_hash = refresh_token_fingerprint(auth_data.get("refresh_token"))
            if not rec_hash or rec_hash == cur_hash:
                rec_status = str(rec.get("status") or "").strip().lower()
                if rec_status:
                    auth_status = rec_status
                    if not auth_reason:
                        auth_reason = str(rec.get("reason") or "").strip()

        # Merge gateway health.json reauth_needed / refresh_failed isolation.
        health_state = ""
        for candidate_alias in {safe_health_alias(name, row_id), name, row_id}:
            if not candidate_alias:
                continue
            ev = active_health.get(f"{candidate_alias}/codex/refresh_failed")
            if isinstance(ev, dict) and ev.get("state") in ("reauth_needed", "failed"):
                health_state = str(ev.get("state") or "")
                break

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
            "auth_reason": auth_reason or (f"gateway:{health_state}" if health_state else ""),
            "health_state": health_state,
            "remaining_percent": rem,
            "reset_credits": resets,
        }
        explicitly_healthy = bool(u) and not usage_error and auth_status in ("valid", "quota_exhausted")
        needs_relogin = (
            auth_status == "invalid"
            or (health_state == "reauth_needed" and not explicitly_healthy)
            or (auth_status not in ("valid", "quota_exhausted", "transient") and usage_error in LOGGED_OUT_ERRORS)
        )
        if not usage_error and auth_status not in UNHEALTHY_AUTH_STATUSES and health_state != "reauth_needed" and (rem >= 2 or resets > 0):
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
    _, config_home, accounts_path, _ = resolve_paths(home)
    if not accounts_path.is_file():
        raise WorkflowError("codex_accounts_missing")
    accounts_doc = json.loads(accounts_path.read_text(encoding="utf-8"))
    auth_status_doc, health_doc = load_local_invalid_state(accounts_path, config_home)
    usage_rows = fetch_usage_rows()
    return build_relogin_plan(
        accounts_doc,
        usage_rows,
        account_query=account_query,
        auth_status_doc=auth_status_doc,
        health_doc=health_doc,
    )


def decorate_authorize_url(auth_url, email, prompt_login):
    parsed = urlparse(auth_url)
    params = dict(parse_qsl(parsed.query, keep_blank_values=True))
    if email:
        params["login_hint"] = email
    if prompt_login:
        params["prompt"] = "login"
    return urlunparse(parsed._replace(query=urlencode(params)))


def resolve_fmu_bin():
    explicit = str(os.environ.get("FMU_BIN") or "").strip()
    if explicit:
        return explicit
    found = shutil.which(DEFAULT_FMU)
    if found:
        return found
    local_bin = Path.home() / ".local" / "bin" / DEFAULT_FMU
    if local_bin.is_file() and os.access(local_bin, os.X_OK):
        return str(local_bin)
    return DEFAULT_FMU


def cua_stdin(payload, *, log=False, timeout=45):
    cua_bin = resolve_fmu_bin()
    env = dict(os.environ)
    if not log:
        env["FMU_LOG"] = "0"
    try:
        res = subprocess.run(
            [cua_bin],
            input=json.dumps(payload),
            capture_output=True,
            text=True,
            timeout=timeout,
            check=False,
            env=env,
        )
    except subprocess.TimeoutExpired:
        raise WorkflowError("cua_timeout") from None
    except OSError:
        raise WorkflowError("fmu_unavailable") from None
    if res.returncode != 0:
        raise WorkflowError("cua_invocation_failed")
    return res.stdout


def open_relogin_tab(auth_url, cua_call=cua_stdin):
    code = (
        f"tab = cua.createBrowserTab('chrome', {auth_url!r}, "
        "{'sessionName': 'quotaswitch-relogin', 'reuseExisting': False}); "
        "f'CHROME_TAB_ID={tab.id}'"
    )
    out = cua_call({"code": code, "sessionLabel": "quotaswitch-relogin"}, log=False, timeout=45)
    m = re.search(r"CHROME_TAB_ID=(\d+)", out)
    if m:
        return int(m.group(1))
    raise WorkflowError("browser_tab_open_failed")


def close_relogin_tab(chrome_tab_id, cua_call=cua_stdin):
    code = f"tab = cua.getTab({int(chrome_tab_id)}); tab.close() if tab else None"
    try:
        cua_call({"code": code, "sessionLabel": "quotaswitch-relogin"}, log=False, timeout=20)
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
        "login",
        "codex",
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


def merge_staged_account(accounts_path, codex_home, row, staged_accounts_path, *, no_activate=False):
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

        if row.get("active") and not no_activate:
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

    clear_persisted_auth_status(accounts_path, row["id"])


def clear_persisted_auth_status(accounts_path, account_id):
    auth_status_path = Path(accounts_path).parent / "auth_status.json"
    if not auth_status_path.is_file():
        return
    lock_path = Path(accounts_path).parent / "auth_status.lock"
    lock_path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    fd = os.open(lock_path, os.O_CREAT | os.O_RDWR, 0o600)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX)
        if not auth_status_path.is_file():
            return
        try:
            doc = json.loads(auth_status_path.read_text(encoding="utf-8"))
        except ValueError:
            return
        accounts = doc.get("accounts") if isinstance(doc, dict) else None
        if isinstance(accounts, dict) and account_id in accounts:
            accounts.pop(account_id, None)
            write_private_json_atomic(auth_status_path, doc)
    finally:
        os.close(fd)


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
        [quotaswitch_bin(), "--json", "account", "usage", "--provider", "codex", row_id],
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


def _inspect_relogin_page_js(target_email, workspace_id):
    return """(() => {
      const targetEmail = __EMAIL__.toLowerCase();
      const targetWs = __WS__;
      const href = String(window.location.href || '');
      const host = String(window.location.hostname || '').toLowerCase();
      const bodyText = String((document.body && document.body.innerText) || '');
      const lowerText = bodyText.toLowerCase();
      const vis = (el) => {
        if (!el) return false;
        const r = el.getBoundingClientRect();
        const s = getComputedStyle(el);
        return r.width > 0 && r.height > 0 && s.visibility !== 'hidden' && s.display !== 'none';
      };
      const buttons = Array.from(document.querySelectorAll('button, a, [role="button"], input[type="submit"]')).filter(vis);
      const btnText = (el) => ((el.innerText || el.textContent || el.value || '').trim().toLowerCase());

      if ((host === 'localhost' || host === '127.0.0.1') && href.includes('/auth/callback')) {
        return JSON.stringify({ state: 'callback_complete', url: href });
      }
      if (lowerText.includes('codex sign-in complete') || lowerText.includes('you may close this window')) {
        return JSON.stringify({ state: 'callback_complete', url: href });
      }
      if (host === 'auth.openai.com' && lowerText.includes('you do not have an account because it has been deleted or deactivated')) {
        return JSON.stringify({ state: 'account_disabled' });
      }
      const captchaFrame = Array.from(document.querySelectorAll('iframe')).find((f) => {
        const src = String(f.src || '').toLowerCase();
        return vis(f) && (src.includes('turnstile') || src.includes('arkose') || src.includes('hcaptcha') || src.includes('recaptcha') || src.includes('challenge'));
      });
      if (
        captchaFrame ||
        lowerText.includes('verify you are human') ||
        lowerText.includes('just a moment') ||
        lowerText.includes('complete the security check') ||
        lowerText.includes('unusual activity')
      ) {
        return JSON.stringify({ state: 'captcha', url: href });
      }
      if (host.includes('accounts.google.com')) {
        if (
          lowerText.includes('2-step verification') ||
          lowerText.includes('verify it') ||
          lowerText.includes('tap yes on your phone') ||
          lowerText.includes('use your passkey') ||
          lowerText.includes('enter a verification code')
        ) {
          return JSON.stringify({ state: 'google_2fa', url: href });
        }
        const accounts = Array.from(document.querySelectorAll('[data-identifier], [data-email]')).filter(vis);
        const hasMatch = accounts.some((el) => {
          const id = String(el.getAttribute('data-identifier') || el.getAttribute('data-email') || '').trim().toLowerCase();
          return id === targetEmail;
        });
        const hasUseAnother = buttons.some((b) => btnText(b).includes('use another account'));
        if (accounts.length > 0 || lowerText.includes('choose an account')) {
          return JSON.stringify({
            state: 'google_chooser',
            url: href,
            has_matching_google_account: hasMatch,
            has_use_another_google: hasUseAnother,
          });
        }
      }

      const splitOtp = Array.from(document.querySelectorAll('input[maxlength="1"]')).filter(vis);
      const singleOtp = Array.from(document.querySelectorAll('input[name="code"], input[autocomplete="one-time-code"], input[inputmode="numeric"]')).filter(vis);
      if (splitOtp.length >= 6 || singleOtp.length > 0 || lowerText.includes('check your inbox') || lowerText.includes('enter the code')) {
        return JSON.stringify({ state: 'otp_screen', url: href });
      }

      const pwInputs = Array.from(document.querySelectorAll('input[type="password"]')).filter(vis);
      if (pwInputs.length > 0) {
        const hasOtpSwitch = buttons.some((b) => {
          const t = btnText(b);
          return t.includes('one-time code') || t.includes('email me a') || t.includes('continue with email');
        });
        return JSON.stringify({ state: 'password_screen', url: href, has_otp_switch: hasOtpSwitch });
      }

      const wsCandidates = Array.from(document.querySelectorAll(
        'input[type="radio"], [role="radio"], [data-workspace-id], [data-account-id], button[value], button[name*="workspace"]'
      )).filter(vis);
      const wsMatches = targetWs && wsCandidates.some((el) => {
        for (const attr of ['value', 'data-workspace-id', 'data-account-id', 'data-id', 'id', 'href']) {
          const v = String(el.getAttribute(attr) || '');
          if (v === targetWs || v.includes(targetWs)) return true;
        }
        return false;
      });
      const hasContinue = buttons.some((b) => {
        const t = btnText(b);
        return t === 'continue' || t === 'authorize' || t === 'allow' || t.startsWith('continue to ');
      });
      const looksLikeWorkspace = (
        lowerText.includes('select a workspace') ||
        lowerText.includes('choose a workspace') ||
        lowerText.includes('workspace') && wsCandidates.length > 0 ||
        lowerText.includes('sign in to codex') ||
        lowerText.includes('authorize')
      );
      if (wsMatches || looksLikeWorkspace) {
        const emailMatchesInPage = (lowerText.match(/[a-z0-9._%+-]+@[a-z0-9.-]+\\.[a-z]{2,}/g) || []);
        const wrongEmail = targetEmail && emailMatchesInPage.length > 0 && !emailMatchesInPage.includes(targetEmail);
        const hasSwitch = buttons.some((b) => {
          const t = btnText(b);
          return t.includes('switch account') || t.includes('log out') || t.includes('sign out') || t.includes('use another account');
        });
        if (wrongEmail && hasSwitch) {
          return JSON.stringify({ state: 'wrong_email', url: href });
        }
        return JSON.stringify({
          state: 'workspace_screen',
          url: href,
          has_matching_workspace: Boolean(wsMatches),
          workspace_count: wsCandidates.length,
          has_continue_btn: hasContinue,
        });
      }

      const emailInputs = Array.from(document.querySelectorAll('input[type="email"], input[name="email"], input[name="username"]')).filter(vis);
      if (emailInputs.length > 0) {
        const hasGoogle = buttons.some((b) => btnText(b).includes('continue with google'));
        return JSON.stringify({ state: 'email_screen', url: href, has_google_btn: hasGoogle });
      }

      const emailMatches = (lowerText.match(/[a-z0-9._%+-]+@[a-z0-9.-]+\\.[a-z]{2,}/g) || []);
      const hasSwitch = buttons.some((b) => {
        const t = btnText(b);
        return t.includes('switch account') || t.includes('log out') || t.includes('sign out') || t.includes('use another account');
      });
      if (targetEmail && emailMatches.length > 0 && !emailMatches.includes(targetEmail) && hasSwitch) {
        return JSON.stringify({ state: 'wrong_email', url: href });
      }

      return JSON.stringify({ state: 'loading', url: href, has_continue_btn: hasContinue });
    })()""".replace("__EMAIL__", json.dumps(target_email or "")).replace("__WS__", json.dumps(workspace_id or ""))


def _parse_fmu_json_marker(output, marker):
    for line in reversed((output or "").splitlines()):
        if marker not in line:
            continue
        raw = line.split(marker, 1)[1].strip()
        try:
            doc = json.loads(raw)
        except ValueError:
            raise WorkflowError("cua_page_inspect_failed") from None
        if isinstance(doc, dict):
            return doc
    raise WorkflowError("cua_page_inspect_failed")


def _run_tab_js_json(chrome_tab_id, js_expr, marker, *, cua_call=cua_stdin, timeout=35):
    repl = (
        "import json as _json; "
        f"tab = cua.getTab({int(chrome_tab_id)}); "
        "assert tab is not None, 'tab_missing'; "
        f"raw = tab.eval({js_expr!r}); "
        "val = _json.loads(raw) if isinstance(raw, str) else raw; "
        "val = _json.loads(val) if isinstance(val, str) else val; "
        f"print({marker!r} + _json.dumps(val))"
    )
    out = cua_call({"code": repl, "sessionLabel": "quotaswitch-relogin"}, log=False, timeout=timeout)
    return _parse_fmu_json_marker(out, marker)


def _submit_email_js(target_email):
    return """(() => {
      const email = __EMAIL__;
      const vis = (el) => {
        const r = el.getBoundingClientRect();
        const s = getComputedStyle(el);
        return r.width > 0 && r.height > 0 && s.visibility !== 'hidden' && s.display !== 'none';
      };
      const inp = Array.from(document.querySelectorAll('input[type="email"], input[name="email"], input[name="username"]')).find(vis);
      if (!inp) return JSON.stringify({ ok: false, reason: 'email_input_missing' });
      inp.focus();
      const desc = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value');
      if (desc && desc.set) desc.set.call(inp, email);
      else inp.value = email;
      inp.dispatchEvent(new Event('input', { bubbles: true }));
      inp.dispatchEvent(new Event('change', { bubbles: true }));
      const btns = Array.from(document.querySelectorAll('button[type="submit"], button, input[type="submit"]')).filter(vis);
      const submit = btns.find((b) => {
        const t = (b.innerText || b.textContent || b.value || '').trim().toLowerCase();
        return t === 'continue' || t === 'next' || b.type === 'submit';
      });
      if (!submit) return JSON.stringify({ ok: false, reason: 'email_submit_missing' });
      submit.click();
      return JSON.stringify({ ok: true });
    })()""".replace("__EMAIL__", json.dumps(target_email or ""))


def _click_button_matching_js(phrases):
    return """(() => {
      const phrases = __PHRASES__;
      const vis = (el) => {
        const r = el.getBoundingClientRect();
        const s = getComputedStyle(el);
        return r.width > 0 && r.height > 0 && s.visibility !== 'hidden' && s.display !== 'none' && !el.disabled;
      };
      const nodes = Array.from(document.querySelectorAll('button, a, [role="button"], input[type="submit"]')).filter(vis);
      const match = nodes.find((el) => {
        const t = (el.innerText || el.textContent || el.value || '').trim().toLowerCase();
        return phrases.some((p) => t === p || t.includes(p));
      });
      if (!match) return JSON.stringify({ ok: false });
      match.click();
      return JSON.stringify({ ok: true });
    })()""".replace("__PHRASES__", json.dumps(list(phrases)))


def _click_google_account_js(target_email):
    return """(() => {
      const target = __EMAIL__.toLowerCase();
      const vis = (el) => {
        const r = el.getBoundingClientRect();
        const s = getComputedStyle(el);
        return r.width > 0 && r.height > 0 && s.visibility !== 'hidden' && s.display !== 'none';
      };
      const el = Array.from(document.querySelectorAll('[data-identifier], [data-email]')).filter(vis).find((node) => {
        const id = String(node.getAttribute('data-identifier') || node.getAttribute('data-email') || '').trim().toLowerCase();
        return id === target;
      });
      if (!el) return JSON.stringify({ ok: false });
      el.click();
      return JSON.stringify({ ok: true });
    })()""".replace("__EMAIL__", json.dumps(target_email or ""))


def _select_workspace_js(workspace_id):
    return """(() => {
      const targetWs = __WS__;
      const vis = (el) => {
        const r = el.getBoundingClientRect();
        const s = getComputedStyle(el);
        return r.width > 0 && r.height > 0 && s.visibility !== 'hidden' && s.display !== 'none';
      };
      const candidates = Array.from(document.querySelectorAll(
        'input[type="radio"], [role="radio"], [data-workspace-id], [data-account-id], button[value], button[name*="workspace"]'
      )).filter(vis);
      const match = candidates.find((el) => {
        for (const attr of ['value', 'data-workspace-id', 'data-account-id', 'data-id', 'id', 'href']) {
          const v = String(el.getAttribute(attr) || '');
          if (v === targetWs || v.includes(targetWs)) return true;
        }
        return false;
      });
      if (match) {
        match.click();
        if (match.tagName === 'INPUT' && match.type === 'radio') {
          match.checked = true;
          match.dispatchEvent(new Event('change', { bubbles: true }));
        }
      } else if (candidates.length > 1) {
        return JSON.stringify({ ok: false, reason: 'workspace_selection_ambiguous' });
      }
      const btns = Array.from(document.querySelectorAll('button, input[type="submit"], [role="button"]')).filter(vis);
      const cont = btns.find((b) => {
        const t = (b.innerText || b.textContent || b.value || '').trim().toLowerCase();
        return t === 'continue' || t === 'authorize' || t === 'allow' || t.startsWith('continue to ');
      });
      if (cont) {
        cont.click();
        return JSON.stringify({ ok: true, clicked_continue: true });
      }
      return JSON.stringify({ ok: Boolean(match), clicked_continue: false });
    })()""".replace("__WS__", json.dumps(workspace_id or ""))


def drive_oauth_login_fmu(
    row,
    chrome_tab_id,
    staged,
    otp_state,
    initial_since_ts,
    *,
    call=rpc,
    cua_call=cua_stdin,
    timeout=DEFAULT_DRIVER_TIMEOUT_SECONDS,
    step_interval=DEFAULT_DRIVER_STEP_INTERVAL_SECONDS,
    otp_post_submit_grace=DEFAULT_OTP_POST_SUBMIT_GRACE_SECONDS,
    max_steps=30,
    now_fn=None,
    monotonic_fn=time.monotonic,
    sleep_fn=time.sleep,
):
    """Deterministic in-process FMU driver for OpenAI OAuth + OTP relogin.

    Eliminates sandboxed `gpt-delegate cua` (`codex exec -s read-only`) failures
    where the worker could not run `fill-otp` / `resend-otp` or inspect sign-in
    state and returned `worker_partial`.
    """
    get_now = now_fn or (lambda: datetime.now(timezone.utc))
    email = row["email"]
    ws_id = row["workspace_id"]
    provider = row["provider"]
    current_since_ts = initial_since_ts
    resends_used = 0
    email_submitted = False
    google_clicked = False
    otp_submitted_at = None
    deadline = monotonic_fn() + float(timeout)

    for _ in range(max_steps):
        if staged.completed():
            return {"status": "completed", "summary": "oauth callback completed"}
        if not staged.is_alive():
            raise WorkflowError("oauth_callback_listener_exited_early")
        if monotonic_fn() >= deadline:
            raise WorkflowError("relogin_driver_timeout")

        snap = _run_tab_js_json(
            chrome_tab_id,
            _inspect_relogin_page_js(email, ws_id),
            "PAGE_STATE=",
            cua_call=cua_call,
        )
        state = str(snap.get("state") or "loading")
        if state != "otp_screen":
            otp_submitted_at = None

        if state == "callback_complete":
            return {"status": "completed", "summary": "oauth callback rendered"}
        if state == "account_disabled":
            raise WorkflowError("account_disabled")
        if state == "captcha":
            raise WorkflowError("human_verification_required")
        if state == "google_2fa":
            raise WorkflowError("google_2fa_required")

        if state == "wrong_email":
            _run_tab_js_json(
                chrome_tab_id,
                _click_button_matching_js(["switch account", "log out", "sign out", "use another account"]),
                "ACTION_RESULT=",
                cua_call=cua_call,
            )
            sleep_fn(step_interval)
            continue

        if state == "google_chooser":
            if snap.get("has_matching_google_account"):
                _run_tab_js_json(
                    chrome_tab_id,
                    _click_google_account_js(email),
                    "ACTION_RESULT=",
                    cua_call=cua_call,
                )
                sleep_fn(step_interval)
                continue
            if snap.get("has_use_another_google"):
                _run_tab_js_json(
                    chrome_tab_id,
                    _click_button_matching_js(["use another account"]),
                    "ACTION_RESULT=",
                    cua_call=cua_call,
                )
                sleep_fn(step_interval)
                continue
            raise WorkflowError("google_account_not_in_chooser")

        if state == "email_screen":
            if provider == "google-oauth2" and snap.get("has_google_btn") and not google_clicked:
                google_clicked = True
                _run_tab_js_json(
                    chrome_tab_id,
                    _click_button_matching_js(["continue with google"]),
                    "ACTION_RESULT=",
                    cua_call=cua_call,
                )
                sleep_fn(step_interval)
                continue
            if not email_submitted:
                req_now = get_now().astimezone(timezone.utc)
                current_since_ts = req_now.strftime("%Y-%m-%dT%H:%M:%SZ")
                if provider == "auth0" and otp_state is not None:
                    otp_state.record_request(email, req_now)
                res = _run_tab_js_json(
                    chrome_tab_id,
                    _submit_email_js(email),
                    "ACTION_RESULT=",
                    cua_call=cua_call,
                )
                if not res.get("ok"):
                    raise WorkflowError(str(res.get("reason") or "email_submit_failed"))
                email_submitted = True
            sleep_fn(step_interval)
            continue

        if state == "password_screen":
            if snap.get("has_otp_switch"):
                req_now = get_now().astimezone(timezone.utc)
                current_since_ts = req_now.strftime("%Y-%m-%dT%H:%M:%SZ")
                if otp_state is not None:
                    otp_state.record_request(email, req_now)
                _run_tab_js_json(
                    chrome_tab_id,
                    _click_button_matching_js(["one-time code", "email me a", "continue with email"]),
                    "ACTION_RESULT=",
                    cua_call=cua_call,
                )
                sleep_fn(step_interval)
                continue
            raise WorkflowError("password_required")

        if state == "otp_screen":
            if otp_submitted_at is not None:
                if (monotonic_fn() - otp_submitted_at) < float(otp_post_submit_grace):
                    sleep_fn(step_interval)
                    continue
                otp_submitted_at = None
                if staged.completed():
                    return {"status": "completed", "summary": "oauth callback completed"}
            try:
                fill_otp(
                    email,
                    current_since_ts,
                    chrome_tab_id,
                    call=call,
                    cua_call=cua_call,
                    state=otp_state,
                    now_fn=now_fn,
                    sleep_fn=sleep_fn,
                )
                otp_submitted_at = monotonic_fn()
            except WorkflowError as exc:
                if staged.completed():
                    return {"status": "completed", "summary": "oauth callback completed"}
                if exc.reason in POLLABLE_OTP_REASONS and resends_used < 1:
                    recheck = _run_tab_js_json(
                        chrome_tab_id,
                        _inspect_relogin_page_js(email, ws_id),
                        "PAGE_STATE=",
                        cua_call=cua_call,
                    )
                    if str(recheck.get("state") or "loading") != "otp_screen":
                        sleep_fn(step_interval)
                        continue
                    resends_used += 1
                    resent = resend_otp(
                        email,
                        chrome_tab_id,
                        cua_call=cua_call,
                        state=otp_state,
                        now_fn=now_fn,
                        sleep_fn=sleep_fn,
                    )
                    current_since_ts = resent["since"]
                    fill_otp(
                        email,
                        current_since_ts,
                        chrome_tab_id,
                        call=call,
                        cua_call=cua_call,
                        state=otp_state,
                        now_fn=now_fn,
                        sleep_fn=sleep_fn,
                    )
                    otp_submitted_at = monotonic_fn()
                else:
                    raise
            sleep_fn(step_interval)
            continue

        if state == "workspace_screen":
            if not snap.get("has_matching_workspace") and int(snap.get("workspace_count") or 0) > 1:
                raise WorkflowError("workspace_selection_ambiguous")
            res = _run_tab_js_json(
                chrome_tab_id,
                _select_workspace_js(ws_id),
                "ACTION_RESULT=",
                cua_call=cua_call,
            )
            if not res.get("ok"):
                raise WorkflowError(str(res.get("reason") or "workspace_selection_failed"))
            sleep_fn(step_interval)
            continue

        sleep_fn(step_interval)

    if staged.completed():
        return {"status": "completed", "summary": "oauth callback completed"}
    raise WorkflowError("relogin_driver_step_limit")


def is_hard_stop_reason(reason):
    text = str(reason or "").strip()
    return text in HARD_STOP_REASONS or text.startswith("identity_mismatch_")


def run_relogin(
    account_query="",
    model=DEFAULT_HELPER_MODEL,
    dry_run=False,
    home=None,
    inter_account_delay=DEFAULT_INTER_ACCOUNT_DELAY_SECONDS,
    sleep_fn=time.sleep,
    driver=DEFAULT_DRIVER,
    no_activate=False,
    all_invalid=False,
    lock_timeout=DEFAULT_LOCK_TIMEOUT_SECONDS,
    lock_held=False,
    cua_call=cua_stdin,
    rpc_call=rpc,
):
    if driver not in ("direct", "cua"):
        raise WorkflowError("invalid_driver")
    if all_invalid and account_query:
        raise WorkflowError("conflicting_account_and_all_invalid")

    _, config_home, accounts_path, codex_home = resolve_paths(home)
    mode = "single" if account_query else "all_invalid"

    lock_ctx = nullcontext() if lock_held else lock_relogin(config_home, timeout=lock_timeout, sleep_fn=sleep_fn)
    with lock_ctx:
        if not accounts_path.is_file():
            raise WorkflowError("codex_accounts_missing")
        accounts_doc = json.loads(accounts_path.read_text(encoding="utf-8"))
        auth_status_doc, health_doc = load_local_invalid_state(accounts_path, config_home)

        # In single-seat direct mode, avoid hammering all healthy seats when local
        # auth_status.json or health.json already confirms this seat is invalid.
        usage_rows = []
        if account_query and driver == "direct":
            local_plan = build_relogin_plan(
                accounts_doc,
                [],
                account_query=account_query,
                auth_status_doc=auth_status_doc,
                health_doc=health_doc,
            )
            if local_plan["logged_out"]:
                plan_data = local_plan
            else:
                usage_rows = fetch_usage_rows(account_query=account_query)
                plan_data = build_relogin_plan(
                    accounts_doc,
                    usage_rows,
                    account_query=account_query,
                    auth_status_doc=auth_status_doc,
                    health_doc=health_doc,
                )
        else:
            usage_rows = fetch_usage_rows()
            plan_data = build_relogin_plan(
                accounts_doc,
                usage_rows,
                account_query=account_query,
                auth_status_doc=auth_status_doc,
                health_doc=health_doc,
            )

        logged_out = plan_data["logged_out"]
        if dry_run or not logged_out:
            return {
                "status": "dry_run" if dry_run else "completed",
                "mode": mode,
                "driver": driver,
                "no_activate": bool(no_activate),
                "total": len(logged_out),
                "recovered_count": 0,
                "hard_stopped_count": 0,
                "failed_count": 0,
                "helper_account": plan_data["helper_account"],
                "logged_out": logged_out,
                "recovered": [],
                "hard_stopped": [],
                "failed": [],
                "renewed": [],
                "blocked": [],
            }

        helper = plan_data["helper_account"]
        if driver == "cua" and not helper:
            raise WorkflowError("no_logged_in_gpt_account")

        bkp = backup(home)
        otp_state = OtpStateStore(otp_state_path(home))
        checkpoint_path = config_home / "relogin-checkpoint.json"
        checkpoint = {
            "started_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
            "backup_path": bkp["path"],
            "mode": mode,
            "driver": driver,
            "no_activate": bool(no_activate),
            "helper_account_id": helper["id"] if helper else "",
            "helper_email": helper["email"] if helper else "",
            "helper_model": model if driver == "cua" else "",
            "rows": {
                r["id"]: {
                    "email": r["email"],
                    "workspace_id": r["workspace_id"],
                    "status": "pending",
                }
                for r in logged_out
            },
        }
        write_private_json_atomic(checkpoint_path, checkpoint)

        renewed = []
        hard_stopped = []
        failed = []
        blocked = []
        script_path = Path(__file__).resolve()

        @contextmanager
        def _driver_env():
            if driver == "cua":
                with helper_codex_env(accounts_doc, helper, codex_home) as env:
                    yield env
            else:
                yield None

        with _driver_env() as worker_env:
            for idx, row in enumerate(logged_out):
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
                        match(row["email"], call=rpc_call)
                    with tempfile.TemporaryDirectory(prefix="qs-relogin-stage-") as stage_dir:
                        os.chmod(stage_dir, 0o700)
                        with start_staged_codex_login(stage_dir, row["name"]) as staged:
                            decorated_url = decorate_authorize_url(staged.auth_url, row["email"], row["prompt_login"])
                            opened_at = datetime.now(timezone.utc)
                            initial_since_ts = opened_at.strftime("%Y-%m-%dT%H:%M:%SZ")
                            if row["provider"] == "auth0":
                                otp_state.record_request(row["email"], opened_at)
                            tab_id = open_relogin_tab(decorated_url, cua_call=cua_call)
                            checkpoint["rows"][row_id]["chrome_tab_id"] = tab_id
                            checkpoint["rows"][row_id]["status"] = "in_progress"
                            write_private_json_atomic(checkpoint_path, checkpoint)

                            if driver == "cua":
                                goal = build_worker_goal(row, tab_id, script_path, initial_since_ts)
                                worker_res = delegate_cua_login(goal, model, worker_env, staged=staged)
                            else:
                                worker_res = drive_oauth_login_fmu(
                                    row,
                                    tab_id,
                                    staged,
                                    otp_state,
                                    initial_since_ts,
                                    call=rpc_call,
                                    cua_call=cua_call,
                                    sleep_fn=sleep_fn,
                                )

                            # Wait briefly for callback server to finish exchanging the PKCE code.
                            if staged.is_alive():
                                try:
                                    staged.wait(timeout=DEFAULT_POST_WORKER_CALLBACK_WAIT_SECONDS)
                                except subprocess.TimeoutExpired:
                                    staged.close()

                            if not staged.completed():
                                reason = worker_res.get("summary") or worker_res.get("data") or "login_callback_not_completed"
                                raise WorkflowError(f"worker_{worker_res.get('status', 'blocked')}:{reason[:160]}")

                            merge_staged_account(
                                accounts_path,
                                codex_home,
                                row,
                                staged.staged_accounts,
                                no_activate=no_activate,
                            )
                        verified = verify_renewed_row(row_id)
                        verified["account_id"] = row_id
                        verified["workspace_id"] = row["workspace_id"]
                        verified["status"] = "recovered"
                        close_relogin_tab(tab_id, cua_call=cua_call)
                        tab_id = None
                        checkpoint["rows"][row_id]["status"] = "completed"
                        checkpoint["rows"][row_id].pop("chrome_tab_id", None)
                        write_private_json_atomic(checkpoint_path, checkpoint)
                        renewed.append(verified)
                except WorkflowError as exc:
                    reason = exc.reason
                    if tab_id is not None and reason not in KEEP_TAB_OPEN_REASONS:
                        close_relogin_tab(tab_id, cua_call=cua_call)
                        tab_id = None
                    hard_stop = is_hard_stop_reason(reason)
                    item_status = "hard_stopped" if hard_stop else "failed"
                    checkpoint["rows"][row_id]["status"] = item_status
                    checkpoint["rows"][row_id]["reason"] = reason
                    if tab_id is None:
                        checkpoint["rows"][row_id].pop("chrome_tab_id", None)
                    write_private_json_atomic(checkpoint_path, checkpoint)
                    entry = {
                        "account_id": row_id,
                        "id": row_id,
                        "email": row["email"],
                        "workspace_id": row["workspace_id"],
                        "chrome_tab_id": tab_id,
                        "status": item_status,
                        "reason": reason,
                    }
                    if hard_stop:
                        hard_stopped.append(entry)
                    else:
                        failed.append(entry)
                    blocked.append(entry)

        status = "completed" if not blocked else ("partial" if renewed else "blocked")
        checkpoint["finished_at"] = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
        checkpoint["status"] = status
        write_private_json_atomic(checkpoint_path, checkpoint)
        summary = {
            "status": status,
            "mode": mode,
            "driver": driver,
            "no_activate": bool(no_activate),
            "total": len(logged_out),
            "recovered_count": len(renewed),
            "hard_stopped_count": len(hard_stopped),
            "failed_count": len(failed),
            "backup_path": bkp["path"],
            "recovered": renewed,
            "hard_stopped": hard_stopped,
            "failed": failed,
            "renewed": renewed,
            "blocked": blocked,
        }
        if helper:
            summary["helper_account"] = {
                "id": helper["id"],
                "email": helper["email"],
                "alias": helper["alias"],
                "model": model if driver == "cua" else "",
            }
        return summary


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

    run_cmd = sub.add_parser("run", help="Re-login one or all invalid Codex OAuth accounts sequentially")
    run_cmd.add_argument("--account", default="", help="Filter by account id, email, alias, or workspace id")
    run_cmd.add_argument("--all-invalid", action="store_true", help="Discover and relog all invalid/reauth_needed Codex OAuth seats sequentially")
    run_cmd.add_argument("--no-activate", action="store_true", help="Preserve the active account and live ~/.codex/auth.json")
    run_cmd.add_argument("--driver", choices=("direct", "cua"), default=DEFAULT_DRIVER, help="Browser automation driver (default: direct in-process FMU)")
    run_cmd.add_argument("--model", default=DEFAULT_HELPER_MODEL, help="GPT model when --driver cua is selected")
    run_cmd.add_argument("--delay", type=float, default=DEFAULT_INTER_ACCOUNT_DELAY_SECONDS, help="Seconds to pause between seats (default: 12)")
    run_cmd.add_argument("--lock-timeout", type=float, default=DEFAULT_LOCK_TIMEOUT_SECONDS, help="Seconds to wait for cross-process relogin.lock (0 = fail fast)")
    run_cmd.add_argument("--lock-held", action="store_true", help=argparse.SUPPRESS)
    run_cmd.add_argument("--dry-run", action="store_true")

    run_all_cmd = sub.add_parser("run-all", help="Batch relogin all refresh_failed/reauth_needed Codex OAuth seats sequentially with --no-activate")
    run_all_cmd.add_argument("--driver", choices=("direct", "cua"), default=DEFAULT_DRIVER, help="Browser automation driver (default: direct in-process FMU)")
    run_all_cmd.add_argument("--model", default=DEFAULT_HELPER_MODEL, help="GPT model when --driver cua is selected")
    run_all_cmd.add_argument("--delay", type=float, default=DEFAULT_INTER_ACCOUNT_DELAY_SECONDS, help="Seconds to pause between seats (default: 12)")
    run_all_cmd.add_argument("--lock-timeout", type=float, default=DEFAULT_LOCK_TIMEOUT_SECONDS, help="Seconds to wait for cross-process relogin.lock (0 = fail fast)")
    run_all_cmd.add_argument("--lock-held", action="store_true", help=argparse.SUPPRESS)
    run_all_cmd.add_argument("--activate-active", action="store_true", help="Allow rewriting live ~/.codex/auth.json if the active seat is relogged")
    run_all_cmd.add_argument("--dry-run", action="store_true")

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
        elif args.command == "run-all":
            result = run_relogin(
                account_query="",
                model=args.model,
                dry_run=args.dry_run,
                inter_account_delay=args.delay,
                driver=args.driver,
                no_activate=not args.activate_active,
                all_invalid=True,
                lock_timeout=args.lock_timeout,
                lock_held=args.lock_held,
            )
        else:
            result = run_relogin(
                account_query=args.account,
                model=args.model,
                dry_run=args.dry_run,
                inter_account_delay=args.delay,
                driver=args.driver,
                no_activate=args.no_activate or args.all_invalid,
                all_invalid=args.all_invalid,
                lock_timeout=args.lock_timeout,
                lock_held=args.lock_held,
            )
        print(json.dumps(result))
        return 0 if result.get("status") != "blocked" else 1
    except WorkflowError as error:
        payload = {"status": "blocked", "reason": error.reason}
        payload.update(error.details)
        print(json.dumps(payload))
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
