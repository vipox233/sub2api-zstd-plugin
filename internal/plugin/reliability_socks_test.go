package plugin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/feeeei/sub2api-plugin-framework/sdk/transport"
)

const socksTestUser = "fixture-socks-account"
const socksTestPassword = "fixture-private-password"

func expectSOCKSFrame(r io.Reader, want []byte, label string) error {
	got := make([]byte, len(want))
	if _, err := io.ReadFull(r, got); err != nil {
		return fmt.Errorf("read %s: %w", label, err)
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("incorrect SOCKS5 %s", label)
	}
	return nil
}

// Authenticate with RFC 1929, then require an RFC 1928 CONNECT with ATYP 3
// (the original DNS name). Only the known loopback TLS fixture is reachable.
func serveSOCKSFixture(c net.Conn, origin string, reply byte) error {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(6 * time.Second))
	var greeting [2]byte
	if _, err := io.ReadFull(c, greeting[:]); err != nil {
		return err
	}
	methods := make([]byte, int(greeting[1]))
	if _, err := io.ReadFull(c, methods); err != nil {
		return err
	}
	if greeting[0] != 5 || !bytes.Contains(methods, []byte{2}) {
		return errors.New("SOCKS5 client did not offer username/password authentication")
	}
	if _, err := c.Write([]byte{5, 2}); err != nil {
		return err
	}
	auth := append([]byte{1, byte(len(socksTestUser))}, socksTestUser...)
	auth = append(auth, byte(len(socksTestPassword)))
	auth = append(auth, socksTestPassword...)
	if err := expectSOCKSFrame(c, auth, "credentials"); err != nil {
		return err
	}
	if _, err := c.Write([]byte{1, 0}); err != nil {
		return err
	}
	const domain = "chatgpt.com"
	connect := append([]byte{5, 1, 0, 3, byte(len(domain))}, domain...)
	connect = append(connect, 1, 187) // port 443
	if err := expectSOCKSFrame(c, connect, "domain CONNECT"); err != nil {
		return err
	}
	if _, err := c.Write([]byte{5, reply, 0, 1, 127, 0, 0, 1, 0, 0}); err != nil {
		return err
	}
	if reply != 0 {
		return nil
	}
	upstream, err := net.DialTimeout("tcp", origin, time.Second)
	if err != nil {
		return err
	}
	defer upstream.Close()
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(c, upstream)
		_ = c.Close()
		close(done)
	}()
	_, _ = io.Copy(upstream, c)
	_ = upstream.Close()
	<-done
	return nil
}

func TestSOCKS5HandshakeRecoveryAndPrivacy(t *testing.T) {
	for _, tc := range []struct {
		name, scheme string
		reply        byte
		canRecover   bool
	}{
		{"host-unreachable", "socks5", 0x04, true},
		{"connection-refused", "socks5h", 0x05, true},
		{"ruleset-denied", "socks5", 0x02, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := requestFixture(40)
			var posts, connections atomic.Int32
			origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				posts.Add(1)
				if r.TLS == nil || !r.TLS.HandshakeComplete || r.Method != http.MethodPost || r.Host != "chatgpt.com" || r.Header.Get("Content-Encoding") != "zstd" || r.Header.Get("Proxy-Authorization") != "" {
					t.Error("origin received unexpected POST routing, encoding or proxy credentials")
				}
				got, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				checkOriginPayload(t, "zstd", got, body)
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(origin.Close)
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				for {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					reply := tc.reply
					if connections.Add(1) > 1 && tc.canRecover {
						reply = 0
					}
					if err := serveSOCKSFixture(conn, origin.Listener.Addr().String(), reply); err != nil {
						t.Error(err)
						return
					}
				}
			}()
			t.Cleanup(func() { _ = listener.Close(); <-done })
			proxy := url.URL{Scheme: tc.scheme, Host: listener.Addr().String(), User: url.UserPassword(socksTestUser, socksTestPassword)}
			p := testPlugin(t, nil)
			localOriginTransport(t, p, origin, proxy.String())
			meta := oauthMeta(body)
			meta.ProxyURL = proxy.String()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			req := testRequest(t, officialURL, body).WithContext(ctx)
			req.GetBody = nil
			resp, err := p.RoundTrip(req, meta)
			diagnostic := ""
			if tc.canRecover {
				closeResponse(t, resp, err)
				if posts.Load() != 1 || connections.Load() != 2 {
					t.Fatalf("proxy handshakes=%d origin POSTs=%d; want 2 and 1", connections.Load(), posts.Load())
				}
			} else {
				if resp != nil {
					_ = resp.Body.Close()
				}
				var failure *transport.Error
				if !errors.As(err, &failure) || failure.RequestSent || posts.Load() != 0 || connections.Load() != 1 {
					t.Fatalf("ruleset rejection: handshakes=%d origin POSTs=%d error=%v", connections.Load(), posts.Load(), err)
				}
				diagnostic = err.Error()
				if !strings.Contains(strings.ToLower(diagnostic), "ruleset") && !strings.Contains(diagnostic, "规则") && !strings.Contains(diagnostic, "0x02") {
					t.Fatalf("SOCKS5 reply 0x02 lost its cause: %s", diagnostic)
				}
			}
			report := latestHealthRequest(t, p)
			if len(report.Transfers) == 0 || report.Recovered != tc.canRecover || report.Transfers[0].Read != 0 || report.Transfers[0].Evidence != "before_request" {
				t.Fatalf("incorrect SOCKS5 preflight evidence: %+v", report)
			}
			phase := strings.ToLower(report.Transfers[0].Phase)
			if !strings.Contains(phase, "socks") && phase != "proxy_connect" {
				t.Fatalf("SOCKS5 negotiation attributed to %q", phase)
			}
			diagnostic += string(p.Health(t.Context()).StatusJSON)
			for _, secret := range []string{socksTestUser, socksTestPassword, listener.Addr().String()} {
				if strings.Contains(diagnostic, secret) {
					t.Fatal("proxy identity or address escaped into the error or health report")
				}
			}
		})
	}
}

// A SOCKS server may accept TCP immediately, then stop replying during its
// remote CONNECT. The setup deadline must expire there and disappear on success.
func TestSOCKS5DeadlineAppliesOnlyToHandshake(t *testing.T) {
	for _, stall := range []bool{true, false} {
		name := "established-tunnel"
		if stall {
			name = "silent-proxy"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, peer := net.Pipe()
				defer client.Close()
				defer peer.Close()
				rt := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return client, nil }}
				configureSOCKS(rt, &url.URL{Scheme: "socks5", Host: "fixture.invalid:1080"})
				peerDone := make(chan error, 1)
				stop := make(chan struct{})
				defer close(stop)
				go func() {
					handshake := func() error {
						if err := expectSOCKSFrame(peer, []byte{5, 1, 0}, "greeting"); err != nil {
							return err
						}
						if _, err := peer.Write([]byte{5, 0}); err != nil {
							return err
						}
						const host = "remote.example"
						connect := append([]byte{5, 1, 0, 3, byte(len(host))}, host...)
						connect = append(connect, 1, 187)
						if err := expectSOCKSFrame(peer, connect, "remote CONNECT"); err != nil {
							return err
						}
						if stall {
							<-stop
							return nil
						}
						if _, err := peer.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}); err != nil {
							return err
						}
						time.Sleep(2 * time.Minute)
						_, err := peer.Write([]byte{'!'})
						return err
					}
					peerDone <- handshake()
				}()
				ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
				defer cancel()
				start := time.Now()
				conn, err := rt.DialContext(ctx, "tcp", "remote.example:443")
				if stall {
					var timeout net.Error
					if !errors.As(err, &timeout) || !timeout.Timeout() || ctx.Err() != nil || time.Since(start) != time.Minute {
						t.Fatalf("SOCKS5 handshake deadline: err=%v elapsed=%s caller=%v", err, time.Since(start), ctx.Err())
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				var b [1]byte
				if _, err := io.ReadFull(conn, b[:]); err != nil || b[0] != '!' || time.Since(start) != 2*time.Minute {
					t.Fatalf("SOCKS5 setup timeout leaked into the live tunnel: byte=%q err=%v elapsed=%s", b, err, time.Since(start))
				}
				if err := <-peerDone; err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}
