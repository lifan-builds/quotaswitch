// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/http2"
)

var errALPNNotH2 = errors.New("upstream did not negotiate HTTP/2 via ALPN")

// CodexRustlsClientHelloSpec returns an authentic, deterministic TLS ClientHello
// matching rustls 0.23 (used by native codex_cli_rs / hyper-rustls).
// Unlike stock Go crypto/tls, rustls places AES-256-GCM ahead of AES-128-GCM,
// omits legacy CBC suites, and emits rustls's canonical TLS 1.3 extension order.
func CodexRustlsClientHelloSpec(alpn []string) *utls.ClientHelloSpec {
	exts := []utls.TLSExtension{
		&utls.SupportedVersionsExtension{Versions: []uint16{utls.VersionTLS13, utls.VersionTLS12}},
		&utls.SupportedCurvesExtension{Curves: []utls.CurveID{
			utls.X25519,
			utls.CurveP256,
			utls.CurveP384,
		}},
		&utls.SupportedPointsExtension{SupportedPoints: []byte{0x00}},
		&utls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: []utls.SignatureScheme{
			utls.ECDSAWithP384AndSHA384,
			utls.ECDSAWithP256AndSHA256,
			utls.Ed25519,
			utls.PSSWithSHA512,
			utls.PSSWithSHA384,
			utls.PSSWithSHA256,
			utls.PKCS1WithSHA512,
			utls.PKCS1WithSHA384,
			utls.PKCS1WithSHA256,
		}},
		&utls.SNIExtension{},
		&utls.ExtendedMasterSecretExtension{},
	}
	if len(alpn) > 0 {
		protos := append([]string(nil), alpn...)
		exts = append(exts, &utls.ALPNExtension{AlpnProtocols: protos})
	}
	exts = append(exts,
		&utls.PSKKeyExchangeModesExtension{Modes: []uint8{utls.PskModeDHE}},
		&utls.KeyShareExtension{KeyShares: []utls.KeyShare{{Group: utls.X25519}}},
	)
	return &utls.ClientHelloSpec{
		TLSVersMax: utls.VersionTLS13,
		TLSVersMin: utls.VersionTLS12,
		CipherSuites: []uint16{
			utls.TLS_AES_256_GCM_SHA384,
			utls.TLS_AES_128_GCM_SHA256,
			utls.TLS_CHACHA20_POLY1305_SHA256,
			utls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
			utls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			utls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
			utls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			utls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			utls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
			0x00ff, // TLS_EMPTY_RENEGOTIATION_INFO_SCSV
		},
		CompressionMethods: []byte{0x00},
		Extensions:         exts,
	}
}

// DialCodexTLS establishes a TLS connection using the deterministic rustls 0.23
// ClientHello profile matching codex_cli_rs.
func DialCodexTLS(ctx context.Context, network, addr string, alpn []string, baseTLS *tls.Config) (*utls.UConn, error) {
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	rawConn, err := dialer.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	serverName := ""
	if baseTLS != nil {
		serverName = baseTLS.ServerName
	}
	if serverName == "" {
		if host, _, splitErr := net.SplitHostPort(addr); splitErr == nil {
			serverName = host
		} else {
			serverName = addr
		}
	}
	ucfg := &utls.Config{
		ServerName: serverName,
		NextProtos: append([]string(nil), alpn...),
	}
	if baseTLS != nil {
		ucfg.RootCAs = baseTLS.RootCAs
		ucfg.InsecureSkipVerify = baseTLS.InsecureSkipVerify
	}
	uconn := utls.UClient(rawConn, ucfg, utls.HelloCustom)
	if err := uconn.ApplyPreset(CodexRustlsClientHelloSpec(alpn)); err != nil {
		_ = rawConn.Close()
		return nil, err
	}
	if err := uconn.HandshakeContext(ctx); err != nil {
		_ = rawConn.Close()
		return nil, err
	}
	return uconn, nil
}

// CodexTransport is an http.RoundTripper that speaks HTTP/2 (preferred) and
// HTTP/1.1 (fallback) over the deterministic rustls 0.23 uTLS fingerprint.
type CodexTransport struct {
	h1 *http.Transport
	h2 *http2.Transport

	mu     sync.Mutex
	h1Only map[string]bool
}

// NewCodexTransport builds a CodexTransport with the given response header timeout.
func NewCodexTransport(responseHeaderTimeout time.Duration) *CodexTransport {
	return NewCodexTransportWithTLS(responseHeaderTimeout, nil)
}

// NewCodexTransportWithTLS builds a CodexTransport honoring optional TLS config
// (such as custom RootCAs in tests).
func NewCodexTransportWithTLS(responseHeaderTimeout time.Duration, baseTLS *tls.Config) *CodexTransport {
	h1 := http.DefaultTransport.(*http.Transport).Clone()
	h1.ForceAttemptHTTP2 = false
	if responseHeaderTimeout > 0 {
		h1.ResponseHeaderTimeout = responseHeaderTimeout
	}
	h1.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return DialCodexTLS(ctx, network, addr, []string{"http/1.1"}, baseTLS)
	}

	h2 := &http2.Transport{
		AllowHTTP:                  false,
		ReadIdleTimeout:            30 * time.Second,
		PingTimeout:                15 * time.Second,
		MaxReadFrameSize:           16384,
		MaxDecoderHeaderTableSize:  4096,
		MaxEncoderHeaderTableSize:  4096,
		StrictMaxConcurrentStreams: true,
		DialTLSContext: func(ctx context.Context, network, addr string, cfg *tls.Config) (net.Conn, error) {
			effectiveTLS := baseTLS
			if effectiveTLS == nil {
				effectiveTLS = cfg
			} else if cfg != nil && cfg.ServerName != "" && effectiveTLS.ServerName == "" {
				cp := effectiveTLS.Clone()
				cp.ServerName = cfg.ServerName
				effectiveTLS = cp
			}
			uconn, err := DialCodexTLS(ctx, network, addr, []string{"h2", "http/1.1"}, effectiveTLS)
			if err != nil {
				return nil, err
			}
			if uconn.ConnectionState().NegotiatedProtocol != "h2" {
				_ = uconn.Close()
				return nil, errALPNNotH2
			}
			return uconn, nil
		},
	}

	return &CodexTransport{
		h1:     h1,
		h2:     h2,
		h1Only: make(map[string]bool),
	}
}

func (t *CodexTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil || !strings.EqualFold(req.URL.Scheme, "https") {
		return t.h1.RoundTrip(req)
	}
	host := strings.ToLower(req.URL.Host)
	t.mu.Lock()
	useH1 := t.h1Only[host]
	t.mu.Unlock()
	if useH1 {
		return t.h1.RoundTrip(req)
	}
	resp, err := t.h2.RoundTrip(req)
	if err != nil && errors.Is(err, errALPNNotH2) {
		t.mu.Lock()
		t.h1Only[host] = true
		t.mu.Unlock()
		return t.h1.RoundTrip(req)
	}
	return resp, err
}

func (t *CodexTransport) ResponseHeaderTimeout() time.Duration {
	if t == nil || t.h1 == nil {
		return 0
	}
	return t.h1.ResponseHeaderTimeout
}

func (t *CodexTransport) CloseIdleConnections() {
	if t == nil {
		return
	}
	if t.h1 != nil {
		t.h1.CloseIdleConnections()
	}
	if t.h2 != nil {
		t.h2.CloseIdleConnections()
	}
}
