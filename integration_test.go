package electrum

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestIntegrationElectrum(t *testing.T) {
	endpoint := os.Getenv("ELECTRUM_TEST_ENDPOINT")
	address := os.Getenv("ELECTRUM_TEST_ADDRESS")
	if endpoint == "" || address == "" {
		t.Skip("set ELECTRUM_TEST_ENDPOINT and ELECTRUM_TEST_ADDRESS to run the server smoke test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	client, err := Dial(ctx, endpoint, Config{
		Network:     Network(os.Getenv("ELECTRUM_TEST_NETWORK")),
		TLS:         os.Getenv("ELECTRUM_TEST_TLS") == "1",
		DialTimeout: 8 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	info, err := client.ServerInfo()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s, Electrum protocol %s", info.Software, info.ProtocolVersion)

	if err := client.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Balance(ctx, address); err != nil {
		t.Fatal(err)
	}
	if _, err := client.ListUnspent(ctx, address); err != nil {
		t.Fatal(err)
	}
	header, err := client.BlockHeader(ctx, 0)
	if err != nil || len(header) != 160 {
		t.Fatalf("genesis header length %d: %v", len(header), err)
	}
	headers, err := client.BlockHeaders(ctx, 0, 1)
	if err != nil || len(headers) != 1 || headers[0] != header {
		t.Fatalf("batch genesis header mismatch: %v, %v", headers, err)
	}
	subscriptions, err := client.SubscribeAddresses(ctx, address)
	if err != nil || len(subscriptions) != 1 || subscriptions[0].Err != nil {
		t.Fatalf("subscribe: %+v, %v", subscriptions, err)
	}
	if err := client.UnsubscribeAddresses(ctx, address); err != nil {
		t.Fatal(err)
	}
}
