// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

type capturedClientHello struct {
	ciphers []uint16
	exts    []uint16
}

func captureClientHello(t *testing.T, dialFn func(addr string)) capturedClientHello {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	resCh := make(chan capturedClientHello, 1)
	errCh := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			errCh <- err
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		hdr := make([]byte, 5)
		if _, err := io.ReadFull(conn, hdr); err != nil {
			errCh <- err
			return
		}
		recLen := int(binary.BigEndian.Uint16(hdr[3:5]))
		rec := make([]byte, recLen)
		if _, err := io.ReadFull(conn, rec); err != nil {
			errCh <- err
			return
		}
		parsed, err := parseClientHello(rec)
		if err != nil {
			errCh <- err
			return
		}
		resCh <- parsed
	}()

	dialFn(ln.Addr().String())
	select {
	case err := <-errCh:
		t.Fatalf("capture ClientHello failed: %v", err)
	case ch := <-resCh:
		return ch
	case <-time.After(3 * time.Second):
		t.Fatal("timed out capturing ClientHello")
	}
	return capturedClientHello{}
}

func parseClientHello(rec []byte) (capturedClientHello, error) {
	if len(rec) < 42 || rec[0] != 0x01 {
		return capturedClientHello{}, fmt.Errorf("not a ClientHello handshake record (len=%d)", len(rec))
	}
	pos := 4 + 2 + 32 // handshake hdr + client_version + random
	if pos >= len(rec) {
		return capturedClientHello{}, fmt.Errorf("truncated session id")
	}
	sidLen := int(rec[pos])
	pos += 1 + sidLen
	if pos+2 > len(rec) {
		return capturedClientHello{}, fmt.Errorf("truncated cipher suites")
	}
	csLen := int(binary.BigEndian.Uint16(rec[pos : pos+2]))
	pos += 2
	if pos+csLen > len(rec) {
		return capturedClientHello{}, fmt.Errorf("truncated cipher suite list")
	}
	var out capturedClientHello
	for i := 0; i < csLen; i += 2 {
		out.ciphers = append(out.ciphers, binary.BigEndian.Uint16(rec[pos+i:pos+i+2]))
	}
	pos += csLen
	if pos >= len(rec) {
		return out, nil
	}
	compLen := int(rec[pos])
	pos += 1 + compLen
	if pos+2 > len(rec) {
		return out, nil
	}
	extTotal := int(binary.BigEndian.Uint16(rec[pos : pos+2]))
	pos += 2
	end := min(len(rec), pos+extTotal)
	for pos+4 <= end {
		extType := binary.BigEndian.Uint16(rec[pos : pos+2])
		extLen := int(binary.BigEndian.Uint16(rec[pos+2 : pos+4]))
		out.exts = append(out.exts, extType)
		pos += 4 + extLen
	}
	return out, nil
}

func TestCodexTLSDialerDiffersFromStockGoAndMatchesRustls(t *testing.T) {
	stock := captureClientHello(t, func(addr string) {
		conn, err := tls.Dial("tcp", addr, &tls.Config{ServerName: "chatgpt.com", InsecureSkipVerify: true})
		if err == nil {
			_ = conn.Close()
		}
	})

	dialRustls := func() capturedClientHello {
		return captureClientHello(t, func(addr string) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			conn, err := DialCodexTLS(ctx, "tcp", addr, []string{"h2", "http/1.1"}, &tls.Config{ServerName: "chatgpt.com", InsecureSkipVerify: true})
			if err == nil {
				_ = conn.Close()
			}
		})
	}
	r1 := dialRustls()
	r2 := dialRustls()

	if len(r1.ciphers) == 0 || r1.ciphers[0] != 0x1302 {
		t.Fatalf("first rustls cipher = %#x, want 0x1302 (TLS_AES_256_GCM_SHA384)", r1.ciphers)
	}
	if !slices.Equal(r1.ciphers, r2.ciphers) || !slices.Equal(r1.exts, r2.exts) {
		t.Fatalf("Codex TLS fingerprint is not stable across dials: r1=%+v r2=%+v", r1, r2)
	}
	if slices.Equal(r1.ciphers, stock.ciphers) && slices.Equal(r1.exts, stock.exts) {
		t.Fatalf("Codex TLS ClientHello matched stock Go crypto/tls: %+v", r1)
	}
	// Ensure legacy CBC suites present in stock Go crypto/tls are excluded.
	for _, c := range r1.ciphers {
		if c == tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA || c == tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA {
			t.Fatalf("unexpected CBC cipher suite %#x in rustls profile", c)
		}
	}
}

func TestCodexTransportHTTP2AndHTTP1Fallback(t *testing.T) {
	// 1. HTTP/2 TLS server: must negotiate HTTP/2.0 via uTLS ALPN and fire GotFirstResponseByte.
	h2Srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Proto", r.Proto)
		_, _ = io.WriteString(w, "ok-h2")
	}))
	h2Srv.EnableHTTP2 = true
	h2Srv.StartTLS()
	defer h2Srv.Close()

	pool := x509.NewCertPool()
	pool.AddCert(h2Srv.Certificate())
	tr := NewCodexTransportWithTLS(5*time.Second, &tls.Config{RootCAs: pool})
	defer tr.CloseIdleConnections()

	client := &http.Client{Transport: tr}
	var gotFirstByte atomic.Bool
	req, err := http.NewRequestWithContext(
		httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
			GotFirstResponseByte: func() { gotFirstByte.Store(true) },
		}),
		http.MethodGet, h2Srv.URL, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("H2 request failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.Proto != "HTTP/2.0" || string(body) != "ok-h2" {
		t.Fatalf("H2 response = (%q, %q), want (HTTP/2.0, ok-h2)", resp.Proto, string(body))
	}
	if !gotFirstByte.Load() {
		t.Fatal("expected httptrace.GotFirstResponseByte to fire on HTTP/2 uTLS request")
	}

	// 2. HTTP/1.1-only TLS server: must cleanly fall back to HTTP/1.1 via uTLS.
	h1Srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok-h1")
	}))
	defer h1Srv.Close()

	pool1 := x509.NewCertPool()
	pool1.AddCert(h1Srv.Certificate())
	tr1 := NewCodexTransportWithTLS(5*time.Second, &tls.Config{RootCAs: pool1})
	defer tr1.CloseIdleConnections()
	resp1, err := (&http.Client{Transport: tr1}).Get(h1Srv.URL)
	if err != nil {
		t.Fatalf("H1 fallback request failed: %v", err)
	}
	body1, _ := io.ReadAll(resp1.Body)
	_ = resp1.Body.Close()
	if resp1.Proto != "HTTP/1.1" || string(body1) != "ok-h1" {
		t.Fatalf("H1 fallback response = (%q, %q), want (HTTP/1.1, ok-h1)", resp1.Proto, string(body1))
	}
}
