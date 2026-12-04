package electrum

import (
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/base58"
)

type subscriptionReply struct {
	results []AddressSubscription
	err     error
}

func subscribeAsync(ctx context.Context, client *Client, addresses ...string) <-chan subscriptionReply {
	results := make(chan subscriptionReply, 1)
	go func() {
		replies, err := client.SubscribeAddresses(ctx, addresses...)
		results <- subscriptionReply{replies, err}
	}()
	return results
}

func notification(hash string, status any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "method": subscribeMethod, "params": []any{hash, status}}
}

func update(t *testing.T, client *Client, ctx context.Context) AddressUpdate {
	t.Helper()
	select {
	case value, ok := <-client.Updates():
		if !ok {
			t.Fatalf("update stream closed: %v", client.UpdatesErr())
		}
		return value
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return AddressUpdate{}
	}
}

// A pong means the reader has processed every earlier notification on the connection.
func pingBarrier(t *testing.T, ctx context.Context, client *Client, peer *testPeer) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- client.Ping(ctx) }()
	peer.sendTest(t, reply(peer.expect(t, "server.ping"), nil))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestSharedUpdatesAndUnsubscribeBarrier(t *testing.T) {
	client, peer := openPeer(t, Config{}, "1.4.2")
	ctx := testContext(t)
	subscriptions := subscribeAsync(ctx, client, testAddressA, testAddressB)
	first := peer.expect(t, subscribeMethod)
	second := peer.expect(t, subscribeMethod)
	hashA, hashB := first.Params.([]any)[0].(string), second.Params.([]any)[0].(string)
	peer.sendTest(t, reply(second, "initial-b"))
	peer.sendTest(t, reply(first, nil))
	// Send changes immediately after acknowledgement, potentially before SubscribeAddresses returns.
	peer.sendTest(t, notification(hashA, "a-1"))
	peer.sendTest(t, notification(hashB, "b-1"))
	results := <-subscriptions
	if results.err != nil || len(results.results) != 2 || results.results[0].Err != nil || results.results[1].Err != nil {
		t.Fatalf("subscriptions = %+v", results)
	}
	if results.results[0].Status.HasHistory || results.results[1].Status.Hash != "initial-b" {
		t.Fatalf("unexpected initial statuses: %+v", results.results)
	}
	pingBarrier(t, ctx, client, peer)
	// A-1 is waiting to be sent. A-2 joins the internal queue behind B-1.
	peer.sendTest(t, notification(hashA, "a-2"))
	pingBarrier(t, ctx, client, peer)

	removed := make(chan error, 1)
	go func() { removed <- client.UnsubscribeAddresses(ctx, testAddressA) }()
	remote := peer.expect(t, unsubscribeMethod)
	if remote.Params.([]any)[0] != hashA {
		t.Fatalf("unsubscribed from %v, want %s", remote.Params, hashA)
	}
	peer.sendTest(t, notification(hashA, "a-during-unsubscribe"))
	peer.sendTest(t, reply(remote, true))
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
	peer.sendTest(t, notification(hashA, "a-late"))
	peer.sendTest(t, notification(hashB, nil))
	pingBarrier(t, ctx, client, peer)

	for _, want := range []ScriptStatus{{Hash: "b-1", HasHistory: true}, {}} {
		event := update(t, client, ctx)
		if event.Address != testAddressB || event.Status != want || event.ScriptHash != ScriptHash(hashB) || event.Resynced {
			t.Fatalf("got %+v, want %q status %+v", event, testAddressB, want)
		}
	}
	select {
	case event := <-client.Updates():
		t.Fatalf("unexpected remaining event: %+v", event)
	default:
	}
}

func TestLocalUnsubscribeOnProtocol14(t *testing.T) {
	client, peer := openPeer(t, Config{}, "1.4")
	ctx := testContext(t)
	subscriptions := subscribeAsync(ctx, client, testAddressA, testAddressB)
	first, second := peer.expect(t, subscribeMethod), peer.expect(t, subscribeMethod)
	peer.sendTest(t, reply(first, nil))
	peer.sendTest(t, reply(second, nil))
	if result := <-subscriptions; result.err != nil || result.results[0].Err != nil || result.results[1].Err != nil {
		t.Fatalf("subscription result: %+v", result)
	}
	if err := client.UnsubscribeAddresses(ctx, testAddressA, testAddressA, "not registered"); err != nil {
		t.Fatal(err)
	}
	peer.sendTest(t, notification(first.Params.([]any)[0].(string), "ignored"))
	peer.sendTest(t, notification(second.Params.([]any)[0].(string), "kept"))
	pingBarrier(t, ctx, client, peer)
	if event := update(t, client, ctx); event.Address != testAddressB || event.Status.Hash != "kept" {
		t.Fatalf("unexpected event: %+v", event)
	}
}

func TestUnsubscribeCommitsBeforeServerRejection(t *testing.T) {
	client, peer := openPeer(t, Config{}, "1.6")
	ctx := testContext(t)
	first := subscribeAsync(ctx, client, testAddressA)
	request := peer.expect(t, subscribeMethod)
	hash := request.Params.([]any)[0].(string)
	peer.sendTest(t, reply(request, nil))
	if result := <-first; result.err != nil || result.results[0].Err != nil {
		t.Fatalf("subscribe: %+v", result)
	}
	peer.sendTest(t, notification(hash, "old"))
	pingBarrier(t, ctx, client, peer)

	result := make(chan error, 1)
	go func() { result <- client.UnsubscribeAddresses(ctx, testAddressA) }()
	peer.sendTest(t, rejected(peer.expect(t, unsubscribeMethod), -42))
	var rpcErr *RPCError
	if err := <-result; !errors.As(err, &rpcErr) || rpcErr.Code != -42 {
		t.Fatalf("expected remote error, got %v", err)
	}

	subscribedAgain := subscribeAsync(ctx, client, testAddressA)
	request = peer.expect(t, subscribeMethod)
	peer.sendTest(t, notification(hash, "stale before second acknowledgement"))
	peer.sendTest(t, reply(request, "new initial"))
	peer.sendTest(t, notification(hash, "new update"))
	if result := <-subscribedAgain; result.err != nil || result.results[0].Err != nil || result.results[0].Status.Hash != "new initial" {
		t.Fatalf("resubscribe: %+v", result)
	}
	if event := update(t, client, ctx); event.Status.Hash != "new update" {
		t.Fatalf("delivered a stale generation: %+v", event)
	}
}

func TestAddressesSharingOneScript(t *testing.T) {
	client, peer := openPeer(t, Config{}, "1.6")
	ctx := testContext(t)
	alias := strings.ToUpper(testTaproot)
	done := subscribeAsync(ctx, client, testTaproot, alias, testTaproot, "invalid")
	request := peer.expect(t, subscribeMethod)
	hash := request.Params.([]any)[0].(string)
	peer.sendTest(t, reply(request, "initial"))
	result := <-done
	if result.err != nil || len(result.results) != 4 || result.results[0].Err != nil || result.results[1].Err != nil || result.results[2].Err != nil || result.results[3].Err == nil {
		t.Fatalf("subscriptions: %+v", result)
	}
	if result.results[0].ScriptHash != result.results[1].ScriptHash {
		t.Fatalf("expected matching script hashes: %+v", result)
	}
	if err := client.UnsubscribeAddresses(ctx, testTaproot); err != nil {
		t.Fatal(err)
	}
	peer.sendTest(t, notification(hash, "alias only"))
	if event := update(t, client, ctx); event.Address != alias {
		t.Fatalf("event addressed to removed alias: %+v", event)
	}
	go func() { _ = client.UnsubscribeAddresses(ctx, alias) }()
	request = peer.expect(t, unsubscribeMethod)
	peer.sendTest(t, reply(request, true))
}

func TestSlowSubscriberDoesNotBlockRPC(t *testing.T) {
	client, peer := openPeer(t, Config{MaxPendingUpdates: 1}, "1.6")
	ctx := testContext(t)
	subscribed := subscribeAsync(ctx, client, testAddressA)
	request := peer.expect(t, subscribeMethod)
	hash := request.Params.([]any)[0].(string)
	peer.sendTest(t, reply(request, nil))
	if result := <-subscribed; result.err != nil || result.results[0].Err != nil {
		t.Fatalf("subscribe: %+v", result)
	}
	for _, status := range []string{"one", "two", "three", "four"} {
		peer.sendTest(t, notification(hash, status))
	}
	pingBarrier(t, ctx, client, peer)
	select {
	case <-client.subscriptions.done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case _, ok := <-client.Updates():
		if ok || !errors.Is(client.UpdatesErr(), ErrSlowSubscriber) {
			t.Fatalf("stream should close on overflow: %v", client.UpdatesErr())
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestCanceledSubscriptionDoesNotReviveLate(t *testing.T) {
	client, peer := openPeer(t, Config{}, "1.6")
	ctx := testContext(t)
	cancelable, cancel := context.WithCancel(ctx)
	defer cancel()
	first := subscribeAsync(cancelable, client, testAddressA)
	request := peer.expect(t, subscribeMethod)
	cancel()
	if reply := <-first; reply.err != nil || !errors.Is(reply.results[0].Err, context.Canceled) {
		t.Fatalf("subscribe cancellation: %+v", reply)
	}
	peer.sendTest(t, reply(request, "late initial state"))
	peer.sendTest(t, notification(request.Params.([]any)[0].(string), "late update"))
	pingBarrier(t, ctx, client, peer)
	select {
	case event := <-client.Updates():
		t.Fatalf("canceled subscription delivered %+v", event)
	default:
	}
}

func waitUpdatesClosed(t *testing.T, client *Client, want error) {
	t.Helper()
	select {
	case _, ok := <-client.Updates():
		if ok || !errors.Is(client.UpdatesErr(), want) {
			t.Fatalf("updates remained active: %v", client.UpdatesErr())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("updates did not close")
	}
}

func TestHundredsOfAddressesUseOneStream(t *testing.T) {
	const count, depth, removedCount = 300, 7, 120
	client, peer := openPeer(t, Config{MaxInFlight: depth, MaxSubscriptions: count}, "1.6")
	ctx := testContext(t)
	addresses := make([]string, count+1)
	for i := range addresses {
		var hash [20]byte
		binary.BigEndian.PutUint32(hash[:], uint32(i))
		addresses[i] = base58.CheckEncode(hash[:], 0)
	}

	subscribed := subscribeAsync(ctx, client, addresses...)
	for start := 0; start < count; start += depth {
		requests := make([]wireRequest, min(depth, count-start))
		for i := range requests {
			requests[i] = peer.expect(t, subscribeMethod)
		}
		for i := len(requests) - 1; i >= 0; i-- {
			peer.sendTest(t, reply(requests[i], nil))
		}
	}
	results := <-subscribed
	if results.err != nil || len(results.results) != count+1 {
		t.Fatalf("subscribe result count=%d, error=%v", len(results.results), results.err)
	}
	for i, result := range results.results[:count] {
		if result.Address != addresses[i] || result.Err != nil || result.Status.HasHistory {
			t.Fatalf("result %d: %+v", i, result)
		}
	}
	if !errors.Is(results.results[count].Err, ErrTooManySubscriptions) {
		t.Fatalf("missing subscription limit error: %+v", results.results[count])
	}

	for _, sub := range results.results[:count] {
		peer.sendTest(t, notification(string(sub.ScriptHash), "before removal"))
	}
	pingBarrier(t, ctx, client, peer)
	unsubscribed := make(chan error, 1)
	go func() { unsubscribed <- client.UnsubscribeAddresses(ctx, addresses[:removedCount]...) }()
	for start := 0; start < removedCount; start += depth {
		requests := make([]wireRequest, min(depth, removedCount-start))
		for i := range requests {
			requests[i] = peer.expect(t, unsubscribeMethod)
			got := requests[i].Params.([]any)[0]
			if got != string(results.results[start+i].ScriptHash) {
				t.Fatalf("remote unsubscribe got %v, want %s", got, results.results[start+i].ScriptHash)
			}
		}
		for _, request := range requests {
			peer.sendTest(t, reply(request, true))
		}
	}
	if err := <-unsubscribed; err != nil {
		t.Fatal(err)
	}
	for _, sub := range results.results[:removedCount] {
		peer.sendTest(t, notification(string(sub.ScriptHash), "late update"))
	}
	pingBarrier(t, ctx, client, peer)
	for _, sub := range results.results[removedCount:count] {
		event := update(t, client, ctx)
		if event.Address != sub.Address || event.Status.Hash != "before removal" {
			t.Fatalf("lost order or delivered removed address: got %+v, want %s", event, sub.Address)
		}
	}
}
