#!/usr/bin/env node
// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.
/**
 * Semi-automated onboarding helper for QuotaSwitch accounts blocked by Google's
 * HTTP 403 `VALIDATION_REQUIRED` (`/v3/signin/challenge/iap/qrcode`).
 *
 * For each unactivated account, this script:
 * 1. Refreshes its OAuth token and fetches the `validation_url` from `:retrieveUserQuotaSummary`.
 * 2. Automatically signs in with the account's email & password and dismisses passkey/selfie prompts
 *    so the browser lands directly on the "Scan the QR code with your phone" screen.
 * 3. Waits for the user to scan the QR code (until the tab reaches `auth_success_gemini` or quota returns 200),
 *    then automatically advances to the next unactivated account.
 *
 * Usage:
 *   AGY_LOGIN_PASS='<password>' node onboard-accounts.mjs [email...]
 */
import { execFileSync } from 'node:child_process';
import { createDecipheriv, createHash } from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import {
  clickAt,
  clickNode,
  connectCdpSocket,
  launchSeededChrome,
  sleep,
  staleDocument,
  submitPasswordChallenge,
} from './cdp-google-auth.mjs';

const PASSWORD = process.env.AGY_LOGIN_PASS || process.env.AGY_PASSWORD || '';
const filterEmails = new Set(
  process.argv
    .slice(2)
    .filter((a) => !a.startsWith('-'))
    .map((a) => a.trim().toLowerCase())
);

function discoverOAuthClient() {
  const lsBuf = fs.readFileSync('/Applications/Antigravity.app/Contents/Resources/bin/language_server');
  const lsStr = lsBuf.toString('latin1');
  const clientId = lsStr.match(/1071006060591-[a-z0-9]+\.apps\.googleusercontent\.com/)[0];
  let clientSecret = '';
  for (const m of lsStr.matchAll(/GOCSPX-[A-Za-z0-9_-]{13,80}/g)) {
    const run = m[0];
    for (let len = 20; len <= run.length; len++) {
      const cand = run.slice(0, len);
      if (
        createHash('sha256').update(cand).digest('hex') ===
        '1d2f041093fd95aa8995a038c711d50a7960da09a505381c09a745d6ad0ecc60'
      ) {
        clientSecret = cand;
        break;
      }
    }
    if (clientSecret) break;
  }
  return { clientId, clientSecret };
}

async function refreshAccessToken(clientId, clientSecret, refreshToken) {
  const r = await fetch('https://oauth2.googleapis.com/token', {
    method: 'POST',
    headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
    body: new URLSearchParams({
      client_id: clientId,
      client_secret: clientSecret,
      refresh_token: refreshToken,
      grant_type: 'refresh_token',
    }),
  });
  const d = await r.json();
  if (!d.access_token) throw new Error(`OAuth refresh failed: ${JSON.stringify(d)}`);
  return d.access_token;
}

async function checkQuotaOrValidationUrl(accessToken) {
  const r = await fetch('https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary', {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      'Content-Type': 'application/json',
      'User-Agent': 'antigravity/2.28.2 darwin/arm64',
    },
    body: '{}',
  });
  const data = await r.json().catch(() => {
    throw new Error(`Invalid quota response (HTTP ${r.status}): expected JSON`);
  });
  let validationUrl = '';
  for (const d of data?.error?.details || []) {
    if (d.metadata?.validation_url) validationUrl = d.metadata.validation_url;
  }
  return { status: r.status, validationUrl };
}

const SNAPSHOT_PREFIX = 'agy-auth-encrypted:v1:';

function decryptSnapshot(raw, keyBuf) {
  const trimmed = raw.trim();
  if (!trimmed.startsWith(SNAPSHOT_PREFIX)) return JSON.parse(trimmed);
  const payload = Buffer.from(trimmed.slice(SNAPSHOT_PREFIX.length), 'base64');
  const nonce = payload.subarray(0, 12);
  const tag = payload.subarray(payload.length - 16);
  const ciphertext = payload.subarray(12, payload.length - 16);
  const decipher = createDecipheriv('aes-256-gcm', keyBuf, nonce);
  decipher.setAAD(Buffer.from(SNAPSHOT_PREFIX));
  decipher.setAuthTag(tag);
  const plain = Buffer.concat([decipher.update(ciphertext), decipher.final()]);
  return JSON.parse(plain.toString('utf8'));
}

function loadStoredTokens(qsBin) {
  const statusOut = execFileSync(qsBin, ['account', 'status', '--json'], { encoding: 'utf8' });
  const listOut = execFileSync(qsBin, ['account', 'list', '--no-usage', '--json'], { encoding: 'utf8' });
  const status = JSON.parse(statusOut)?.data || {};
  const accounts = JSON.parse(listOut)?.data?.accounts || [];
  const keyBuf = status.encryption_key && fs.existsSync(status.encryption_key)
    ? Buffer.from(fs.readFileSync(status.encryption_key, 'utf8').trim(), 'base64')
    : null;
  const rows = [];
  for (const acct of accounts) {
    if (!acct?.id) continue;
    const snapPath = path.join(status.accounts_dir, `${acct.id}.json`);
    if (!fs.existsSync(snapPath)) continue;
    const tok = decryptSnapshot(fs.readFileSync(snapPath, 'utf8'), keyBuf);
    const email = (acct.email || tok.id_token_email || '').trim().toLowerCase();
    rows.push({ email, tok });
  }
  return rows.sort((a, b) => a.email.localeCompare(b.email));
}

const { clientId, clientSecret } = discoverOAuthClient();
const candidates = [];
const qsBin = process.env.QUOTASWITCH_BIN || 'quotaswitch';

for (const { email, tok } of loadStoredTokens(qsBin)) {
  if (filterEmails.size > 0 && !filterEmails.has(email)) continue;
  const accessToken = await refreshAccessToken(clientId, clientSecret, tok.token.refresh_token);
  const { status, validationUrl } = await checkQuotaOrValidationUrl(accessToken);
  if (status === 403 && validationUrl) {
    candidates.push({ email, refreshToken: tok.token.refresh_token, validationUrl });
  } else {
    console.log(`[OK] ${email} is already onboarded (HTTP ${status})`);
  }
}

if (candidates.length === 0) {
  console.log('All accounts are already onboarded!');
  process.exit(0);
}

console.log(`\nFound ${candidates.length} account(s) requiring one-time phone QR verification:`);
for (const c of candidates) console.log(`  - ${c.email}`);

// Open a VISIBLE window so the user can scan the QR code once the script auto-logs in
const chrome = await launchSeededChrome({
  prefix: 'agy-onboard-chrome-',
  offscreen: false,
  windowSize: '980,820',
});

try {
  for (const { email, refreshToken } of candidates) {
    const at = await refreshAccessToken(clientId, clientSecret, refreshToken);
    const { status, validationUrl } = await checkQuotaOrValidationUrl(at);
    if (status === 200 || !validationUrl) {
      console.log(`[OK] ${email} is already onboarded!`);
      continue;
    }

    const cleanVal = validationUrl.replace(/&authuser$/, '');
    const startUrl = `https://accounts.google.com/AccountChooser?Email=${encodeURIComponent(email)}&continue=${encodeURIComponent(cleanVal)}`;
    console.log(`\n=== Preparing ${email} (auto-signing in to reach QR screen) ===`);

    const tab = await chrome.openTab(startUrl);
    try {
      await sleep(2400);
      const { ws, send } = await connectCdpSocket(tab.webSocketDebuggerUrl);

      let pwdTypedAt = 0;
      let loggedQr = false;
      const deadline = Date.now() + 180000; // 3 minutes per QR scan

      while (Date.now() < deadline) {
        const curTargets = await chrome.listTargets();
        const curPage = curTargets.find((x) => x.id === tab.id);
        const curUrl = curPage?.url || '';

        if (curUrl.startsWith('https://developers.google.com/')) {
          console.log(`  [SUCCESS] ${email} verified and onboarded!`);
          await sleep(1200);
          break;
        }

        const doc = await send('DOM.getDocument', {}).catch(staleDocument);
        if (!doc?.root?.nodeId) {
          await sleep(300);
          continue;
        }

        if (curUrl.includes('accountchooser')) {
          await clickNode(send, doc.root.nodeId, `[data-identifier="${email}"], [data-email="${email}"]`);
          await sleep(450);
          continue;
        }

        if (curUrl.includes('/signin/confirmidentifier')) {
          await send('Runtime.evaluate', {
            expression: `(() => {
              const b = Array.from(document.querySelectorAll('#identifierNext button, button')).find(e => /^(next|continue)$/i.test((e.innerText || '').trim()));
              if (b) b.click();
            })()`,
            returnByValue: true,
          }).catch(staleDocument);
          await sleep(500);
          continue;
        }

        if (curUrl.includes('/signin/identifier')) {
          const hasVal = await send('Runtime.evaluate', {
            expression: `Boolean(document.querySelector('input#identifierId, input[type="email"]')?.value)`,
            returnByValue: true,
          }).catch(staleDocument);
          if (hasVal === null) {
            await sleep(300);
            continue;
          }
          if (!hasVal.result?.value) {
            if (await clickNode(send, doc.root.nodeId, 'input#identifierId, input[type="email"]')) {
              await sleep(60);
              for (const ch of email) {
                await send('Input.insertText', { text: ch });
                await sleep(14);
              }
              await sleep(80);
            }
          }
          await clickNode(send, doc.root.nodeId, '#identifierNext button');
          await sleep(550);
          continue;
        }

        if (curUrl.includes('/challenge/pwd') && PASSWORD && (!pwdTypedAt || Date.now() - pwdTypedAt > 3500)) {
          if (await submitPasswordChallenge(send, doc.root.nodeId, PASSWORD)) {
            pwdTypedAt = Date.now();
            await sleep(500);
            continue;
          }
        }

        if (curUrl.includes('myaccount.google.com/verification/selfie') || curUrl.includes('/speedbump/')) {
          const nextParam = new URL(curUrl).searchParams.get('next');
          if (nextParam) {
            await send('Page.navigate', { url: nextParam });
            await sleep(1500);
            continue;
          }
          const pos = await send('Runtime.evaluate', {
            expression: `(() => {
              const btns = Array.from(document.querySelectorAll('button, a, div[role="button"]'));
              for (const b of btns) {
                const t = (b.innerText || '').trim();
                if (/^(not now|skip|no thanks|later|cancel)$/i.test(t)) {
                  const r = b.getBoundingClientRect();
                  if (r.width > 8 && r.height > 8) return { x: Math.round(r.left + r.width / 2), y: Math.round(r.top + r.height / 2) };
                }
              }
              return null;
            })()`,
            returnByValue: true,
          }).catch(staleDocument);
          if (pos?.result?.value) {
            await clickAt(send, pos.result.value.x, pos.result.value.y, 40);
            await sleep(1000);
            continue;
          }
        }

        if (curUrl.includes('/challenge/iap/qrcode') && !loggedQr) {
          const shortLink = await send('Runtime.evaluate', {
            expression: `(document.body?.innerText || '').match(/g\\.co\\/verify\\/[A-Za-z0-9]+/)?.[0] || ''`,
            returnByValue: true,
          }).catch(() => {
            console.warn('Could not read the optional verification link.');
            return null;
          });
          const linkStr = shortLink?.result?.value ? ` (or open https://${shortLink.result.value} on your phone)` : '';
          console.log(`  >>> READY FOR PHONE SCAN: Scan the QR code in the Chrome window for ${email}${linkStr} <<<`);
          loggedQr = true;
        }

        await sleep(600);
      }
      ws.close();
    } finally {
      await chrome.closeTab(tab.id);
    }
  }
} finally {
  await chrome.cleanup();
}
