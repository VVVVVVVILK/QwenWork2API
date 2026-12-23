package netx

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"
)

func TestStreamTransportResponseHeaderTimeout(t *testing.T) {
	cli, err := NewStreamClient("")
	if err != nil {
		t.Fatalf("NewStreamClient: %v", err)
	}
	tr, ok := cli.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("expected *http.Transport, got %T", cli.Transport)
	}
	if tr.ResponseHeaderTimeout < 60*time.Second || tr.ResponseHeaderTimeout > 90*time.Second {
		t.Fatalf("ResponseHeaderTimeout must be in [60s, 90s], got %v", tr.ResponseHeaderTimeout)
	}
}

func TestSOCKS5HandshakeDefaultDeadline(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()

	// 模拟只建连但永不回包的黑洞 SOCKS5 代理
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, errAcc := ln.Accept()
		if errAcc == nil {
			accepted <- conn
		}
	}()
	defer func() {
		select {
		case c := <-accepted:
			_ = c.Close()
		default:
		}
	}()

	u, err := url.Parse("socks5://" + ln.Addr().String())
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	dialer, err := NewSOCKS5Dialer(u)
	if err != nil {
		t.Fatalf("NewSOCKS5Dialer: %v", err)
	}
	if dialer.handshakeTimeout != 20*time.Second {
		t.Fatalf("expected default SOCKS5 handshake timeout 20s, got %v", dialer.handshakeTimeout)
	}

	// 调小单测等待时长，验证即使 ctx 无 deadline 也能在握手超时后正常返回而非永久卡死
	dialer.handshakeTimeout = 150 * time.Millisecond
	start := time.Now()
	conn, err := dialer.DialContext(context.Background(), "tcp", "example.com:443")
	elapsed := time.Since(start)
	if err == nil {
		_ = conn.Close()
		t.Fatalf("expected handshake timeout error on silent proxy")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("handshake took too long (%v), deadline may not have been enforced", elapsed)
	}
}
