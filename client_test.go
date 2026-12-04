package electrum

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

const (
	testAddressA = "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa"
	testAddressB = "1BoatSLRHtKNngkdXEeobR76b53LETtpyT"
	testTaproot  = "bc1pxc3entkl3v09ggcfe9nvcuq720plfu4lf5frm3yw0a39zckuasksl83a2s"
)

type testPeer struct {
	conn   net.Conn
	reader *bufio.Reader
}

func makePeer(conn net.Conn) *testPeer {
	return &testPeer{conn, bufio.NewReader(conn)}
}

func (p *testPeer) handshake(version, genesis string) error {
	versionCall, err := p.request()
	if err != nil {
		return err
	}
	if versionCall.Method != "server.version" || versionCall.Version != "2.0" {
		return fmt.Errorf("unexpected first request: %+v", versionCall)
	}
	if err := p.send(reply(versionCall, [2]string{"mock-electrum", version})); err != nil {
		return err
	}
	features, err := p.request()
	if err != nil {
		return err
	}
	if features.Method != "server.features" {
		return fmt.Errorf("unexpected second request: %+v", features)
	}
	return p.send(reply(features, map[string]string{"genesis_hash": genesis}))
}

func (p *testPeer) request() (wireRequest, error) {
	var request wireRequest
	line, err := p.reader.ReadBytes('\n')
	if err == nil {
		err = json.Unmarshal(line, &request)
	}
	return request, err
}

func (p *testPeer) expect(t testing.TB, method string) wireRequest {
	t.Helper()
	request, err := p.request()
	if err != nil {
		t.Fatal(err)
	}
	if request.Method != method {
		t.Fatalf("got %q, want %q", request.Method, method)
	}
	return request
}

func (p *testPeer) send(message any) error {
	return json.NewEncoder(p.conn).Encode(message)
}

func (p *testPeer) sendTest(t testing.TB, message any) {
	t.Helper()
	if err := p.send(message); err != nil {
		t.Fatal(err)
	}
}

func reply(request wireRequest, result any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result}
}

func rejected(request wireRequest, code int) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": request.ID, "error": RPCError{Code: code, Message: "mock rejection"}}
}

func testContext(t testing.TB) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func openPeer(t testing.TB, config Config, version string) (*Client, *testPeer) {
	t.Helper()
	ctx := testContext(t)
	clientSide, serverSide := net.Pipe()
	t.Cleanup(func() { _ = serverSide.Close() })
	if err := serverSide.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	peer := makePeer(serverSide)
	network := config.Network
	if network == "" {
		network = BitcoinMainnet
	}
	params, err := getNetwork(network)
	if err != nil {
		t.Fatal(err)
	}
	handshake := make(chan error, 1)
	go func() { handshake <- peer.handshake(version, params.genesis) }()
	config.DialContext = func(context.Context, string, string) (net.Conn, error) { return clientSide, nil }
	config.KeepAliveInterval = -1
	client, err := Dial(ctx, "electrum.test:50001", config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if err := <-handshake; err != nil {
		t.Fatal(err)
	}
	return client, peer
}

func TestMultiplexedResponses(t *testing.T) {
	client, peer := openPeer(t, Config{}, "1.6")
	ctx := testContext(t)
	const count = 24
	type result struct {
		want, got int
		err       error
	}
	results := make(chan result, count)
	for i := 0; i < count; i++ {
		go func() {
			var value int
			err := client.Call(ctx, "test.echo", [1]int{i}, &value)
			results <- result{i, value, err}
		}()
	}
	requests := make([]wireRequest, count)
	ids := make(map[uint64]bool)
	for i := range requests {
		request := peer.expect(t, "test.echo")
		if request.ID == 0 || ids[request.ID] {
			t.Fatalf("non-unique ID: %d", request.ID)
		}
		ids[request.ID] = true
		requests[i] = request
	}
	var frames strings.Builder
	encoder := json.NewEncoder(&frames)
	for i := len(requests) - 1; i >= 0; i-- {
		if i == 12 {
			if err := encoder.Encode(map[string]any{"method": "test.notification"}); err != nil {
				t.Fatal(err)
			}
		}
		request := requests[i]
		if err := encoder.Encode(reply(request, request.Params.([]any)[0])); err != nil {
			t.Fatal(err)
		}
	}
	data := frames.String()
	for _, part := range []string{data[:11], data[11:73], data[73:]} {
		if _, err := io.WriteString(peer.conn, part); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < count; i++ {
		response := <-results
		if response.err != nil || response.got != response.want {
			t.Fatalf("response: %+v", response)
		}
	}
}

func TestCancelOneCallLeavesConnectionUsable(t *testing.T) {
	client, peer := openPeer(t, Config{MaxInFlight: 1}, "1.4")
	ctx := testContext(t)
	cancelable, cancel := context.WithCancel(ctx)
	defer cancel()
	first := make(chan error, 1)
	go func() { first <- client.Call(cancelable, "test.slow", nil, nil) }()
	slow := peer.expect(t, "test.slow")
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context cancellation", err)
	}
	ping := make(chan error, 1)
	go func() { ping <- client.Ping(ctx) }()
	fast := peer.expect(t, "server.ping")
	peer.sendTest(t, reply(slow, "late reply"))
	peer.sendTest(t, reply(fast, nil))
	if err := <-ping; err != nil {
		t.Fatal(err)
	}
}

func TestBatchReportsResultsInInputOrder(t *testing.T) {
	client, peer := openPeer(t, Config{}, "1.4.2")
	ctx := testContext(t)
	var first, third string
	calls := []BatchCall{{Method: "a", Result: &first}, {Method: "b"}, {Method: "c", Result: &third}}
	type batchResult struct {
		errors []error
		err    error
	}
	done := make(chan batchResult, 1)
	go func() {
		failures, err := client.Batch(ctx, calls)
		done <- batchResult{failures, err}
	}()
	line, err := peer.reader.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var requests []wireRequest
	if err := json.Unmarshal(line, &requests); err != nil || len(requests) != len(calls) {
		t.Fatalf("invalid batch: %s (%v)", line, err)
	}
	peer.sendTest(t, []any{reply(requests[2], "third"), rejected(requests[1], -42), reply(requests[0], "first")})
	result := <-done
	if result.err != nil || len(result.errors) != 3 || result.errors[0] != nil || result.errors[2] != nil {
		t.Fatalf("unexpected batch result: %+v", result)
	}
	var rpcError *RPCError
	if !errors.As(result.errors[1], &rpcError) || rpcError.Code != -42 || first != "first" || third != "third" {
		t.Fatalf("batch values = %q, %q, %v", first, third, result.errors)
	}
}

func TestLargeRawTransactionAndFrameLimit(t *testing.T) {
	client, peer := openPeer(t, Config{MaxFrameBytes: 96 * 1024}, "1.4")
	ctx := testContext(t)
	result := make(chan error, 1)
	raw := strings.Repeat("1234", 16*1024)
	go func() {
		tx, err := client.RawTransaction(ctx, "txid")
		if tx != raw {
			err = fmt.Errorf("got %d bytes, want %d: %w", len(tx), len(raw), err)
		}
		result <- err
	}()
	request := peer.expect(t, "blockchain.transaction.get")
	peer.sendTest(t, reply(request, raw))
	if err := <-result; err != nil {
		t.Fatal(err)
	}

	go func() { result <- client.Call(ctx, "test.large", nil, nil) }()
	request = peer.expect(t, "test.large")
	// The client may close while the mock is still writing the oversized frame.
	_ = peer.send(reply(request, strings.Repeat("x", 100*1024)))
	if err := <-result; !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("got %v, want frame-size error", err)
	}
}

func TestRejectsWrongGenesis(t *testing.T) {
	ctx := testContext(t)
	conn, other := net.Pipe()
	t.Cleanup(func() { _ = other.Close() })
	go func() { _ = makePeer(other).handshake("1.4", "wrong") }()
	cfg := Config{DialContext: func(context.Context, string, string) (net.Conn, error) { return conn, nil }}
	client, err := Dial(ctx, "mock:50001", cfg)
	if client != nil || !errors.Is(err, ErrWrongNetwork) {
		t.Fatalf("got (%v, %v), want ErrWrongNetwork", client, err)
	}
}

func TestBroadcastOutcomeAfterDisconnect(t *testing.T) {
	client, peer := openPeer(t, Config{}, "1.4")
	ctx := testContext(t)
	result := make(chan error, 1)
	go func() {
		_, err := client.Broadcast(ctx, "deadbeef")
		result <- err
	}()
	peer.expect(t, "blockchain.transaction.broadcast")
	_ = peer.conn.Close()
	if err := <-result; !errors.Is(err, ErrBroadcastUnknown) || !errors.Is(err, ErrDisconnected) {
		t.Fatalf("got %v, want ambiguous broadcast after disconnect", err)
	}
	if _, err := client.Broadcast(ctx, "deadbeef"); !errors.Is(err, ErrDisconnected) || errors.Is(err, ErrBroadcastUnknown) {
		t.Fatalf("got %v, expected only disconnect before attempting broadcast", err)
	}
}

func TestHeaderFormats(t *testing.T) {
	for _, version := range []string{"1.4", "1.6"} {
		t.Run(version, func(t *testing.T) {
			client, peer := openPeer(t, Config{}, version)
			ctx := testContext(t)
			one := strings.Repeat("0a", 80)
			two := strings.Repeat("0b", 80)
			done := make(chan error, 1)
			go func() {
				headers, err := client.BlockHeaders(ctx, 10, 2)
				if err == nil && (len(headers) != 2 || headers[0] != one || headers[1] != two) {
					err = fmt.Errorf("unexpected headers: %v", headers)
				}
				done <- err
			}()
			request := peer.expect(t, "blockchain.block.headers")
			data := map[string]any{"count": 2, "max": 2016}
			if version == "1.4" {
				data["hex"] = one + two
			} else {
				data["headers"] = []string{one, two}
			}
			peer.sendTest(t, reply(request, data))
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestVerboseAmounts(t *testing.T) {
	var tx Tx
	if err := json.Unmarshal([]byte("{\"vout\":[{\"value\":0.00000001,\"n\":2},{\"value\":12.34567890}]}"), &tx); err != nil {
		t.Fatal(err)
	}
	if tx.Vout[0].ValueUnits != 1 || tx.Vout[0].N != 2 || tx.Vout[1].ValueUnits != 1_234_567_890 {
		t.Fatalf("unexpected outputs: %+v", tx.Vout)
	}
	if err := json.Unmarshal([]byte("{\"value\":0.000000001}"), &Vout{}); err == nil {
		t.Fatal("fractional base units were accepted")
	}
}

func TestCloseUnblocksPendingCallsAndAdmission(t *testing.T) {
	client, peer := openPeer(t, Config{MaxInFlight: 1}, "1.4")
	ctx := testContext(t)
	errorsByCall := make(chan error, 2)
	go func() { errorsByCall <- client.Call(ctx, "pending", nil, nil) }()
	peer.expect(t, "pending")
	go func() { errorsByCall <- client.Call(ctx, "waiting for admission", nil, nil) }()
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := <-errorsByCall; !errors.Is(err, ErrClosed) {
			t.Fatalf("RPC returned %v, want ErrClosed", err)
		}
	}
	waitUpdatesClosed(t, client, ErrClosed)
}

func TestScriptHashEncodingMatchesGenericJSON(t *testing.T) {
	const method = "blockchain.scripthash.get_balance"
	for _, value := range []string{
		strings.Repeat("a9", 32),
		strings.Repeat("AZ", 32),
		strings.Repeat("ab", 31) + "\"\n",
		"short",
	} {
		params := [1]ScriptHash{ScriptHash(value)}
		for _, id := range []uint64{1, 200, ^uint64(0)} {
			encoded, err := encodeRequest(id, rpcRequest{method: method, params: params})
			if err != nil {
				t.Fatal(err)
			}
			generic, err := json.Marshal(wireRequest{"2.0", id, method, params})
			if err != nil || string(generic) != string(encoded) {
				t.Fatalf("fast and generic JSON differ: %s vs %s (%v)", encoded, generic, err)
			}
		}
	}
}
