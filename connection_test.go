package electrum

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"math/big"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func TestReconnectRestoresOnlyActiveAddresses(t *testing.T) {
	ctx := testContext(t)
	network, _ := getNetwork(BitcoinMainnet)
	peers := make(chan *testPeer, 2)
	handshakes := make(chan error, 2)
	var attempts atomic.Int32
	reconnectGate := make(chan struct{})
	cfg := Config{Reconnect: true, KeepAliveInterval: -1}
	cfg.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		if attempts.Add(1) > 1 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-reconnectGate:
			}
		}
		conn, other := net.Pipe()
		_ = other.SetDeadline(time.Now().Add(5 * time.Second))
		p := makePeer(other)
		go func() {
			err := p.handshake("1.6", network.genesis)
			if err != nil {
				_ = other.Close()
			}
			handshakes <- err
		}()
		peers <- p
		return conn, nil
	}
	client, err := Dial(ctx, "electrum.test:50001", cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	firstPeer := <-peers
	if err := <-handshakes; err != nil {
		t.Fatal(err)
	}
	subscriptions := subscribeAsync(ctx, client, testAddressA, testAddressB)
	first := firstPeer.expect(t, subscribeMethod)
	second := firstPeer.expect(t, subscribeMethod)
	firstPeer.sendTest(t, reply(first, nil))
	firstPeer.sendTest(t, reply(second, "unchanged-b"))
	if reply := <-subscriptions; reply.err != nil || reply.results[0].Err != nil || reply.results[1].Err != nil {
		t.Fatalf("subscribe: %+v", reply)
	}
	_ = firstPeer.conn.Close()
	<-client.session.done
	if err := client.Ping(ctx); !errors.Is(err, ErrReconnecting) {
		t.Fatalf("got %v, want reconnecting", err)
	}
	if err := client.UnsubscribeAddresses(ctx, testAddressA); err != nil {
		t.Fatal(err)
	}
	close(reconnectGate)
	var secondPeer *testPeer
	select {
	case secondPeer = <-peers:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := <-handshakes; err != nil {
		t.Fatal(err)
	}
	replay := secondPeer.expect(t, subscribeMethod)
	if replay.Params.([]any)[0] != second.Params.([]any)[0] {
		t.Fatalf("restored wrong subscription: %+v", replay)
	}
	secondPeer.sendTest(t, reply(replay, "unchanged-b"))
	resync := update(t, client, ctx)
	if resync.Address != testAddressB || !resync.Resynced || resync.Status.Hash != "unchanged-b" {
		t.Fatalf("resync event: %+v", resync)
	}
	secondPeer.sendTest(t, notification(first.Params.([]any)[0].(string), "removed"))
	secondPeer.sendTest(t, notification(replay.Params.([]any)[0].(string), "changed"))
	change := update(t, client, ctx)
	if change.Address != testAddressB || change.Resynced || change.Status.Hash != "changed" {
		t.Fatalf("regular event: %+v", change)
	}
	pingBarrier(t, ctx, client, secondPeer)
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	waitUpdatesClosed(t, client, ErrClosed)
}

func TestTLSVerification(t *testing.T) {
	cert, roots := testCertificate(t)
	for _, test := range []struct {
		address string
		wantErr bool
	}{
		{"electrum.test:50002", false},
		{"wrong.test:50002", true},
	} {
		t.Run(test.address, func(t *testing.T) {
			ctx := testContext(t)
			conn, other := net.Pipe()
			t.Cleanup(func() { _ = other.Close() })
			_ = other.SetDeadline(time.Now().Add(5 * time.Second))
			server := tls.Server(other, &tls.Config{
				Certificates: []tls.Certificate{cert},
				MaxVersion:   tls.VersionTLS12,
			})
			peer := makePeer(server)
			params, _ := getNetwork(BitcoinMainnet)
			go func() { _ = peer.handshake("1.4", params.genesis) }()
			client, err := Dial(ctx, test.address, Config{
				TLSConfig:         &tls.Config{RootCAs: roots},
				DialContext:       func(context.Context, string, string) (net.Conn, error) { return conn, nil },
				KeepAliveInterval: -1,
			})
			if test.wantErr {
				var hostnameError x509.HostnameError
				if client != nil || !errors.As(err, &hostnameError) {
					t.Fatalf("got %v, want certificate hostname error", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			pingBarrier(t, ctx, client, peer)
		})
	}
}

func testCertificate(t testing.TB) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{"electrum.test", "localhost"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	raw, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(raw)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(parsed)
	return tls.Certificate{Certificate: [][]byte{raw}, PrivateKey: key}, roots
}

func TestNetworkAddressScripts(t *testing.T) {
	bitcoin, _ := getNetwork(BitcoinMainnet)
	litecoin, _ := getNetwork(LitecoinMainnet)
	if _, err := litecoin.script(testAddressA); err == nil {
		t.Fatal("accepted a Bitcoin P2PKH address for Litecoin")
	}
	// The same legacy P2SH address denotes the same locking script on both chains.
	const p2sh = "3J98t1WpEZ73CNmQviecrnyiWrnqRhWNLy"
	left, err := bitcoin.script(p2sh)
	if err != nil {
		t.Fatal(err)
	}
	right, err := litecoin.script(p2sh)
	if err != nil || ScriptHashFromScript(left) != ScriptHashFromScript(right) {
		t.Fatalf("unexpected Litecoin P2SH script: %x, %v", right, err)
	}
}
