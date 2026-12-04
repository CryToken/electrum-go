package electrum

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

type benchmarkReply struct {
	sendAt time.Time
	data   []byte
}

type benchmarkRequest struct {
	ID     uint64          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type benchmarkResponse struct {
	ID     uint64          `json:"id"`
	Result json.RawMessage `json:"result"`
}

var (
	fixtureBalance = json.RawMessage("{\"confirmed\":12345,\"unconfirmed\":42}")
	fixtureUTXO    = json.RawMessage("[{\"tx_hash\":\"00112233\",\"tx_pos\":0,\"height\":15000,\"value\":12345}]")
)

func benchmarkServer(conn net.Conn, hash ScriptHash, delay time.Duration) {
	defer conn.Close()
	reader := bufio.NewReaderSize(conn, 64*1024)
	rawTx, _ := json.Marshal(strings.Repeat("1234", 8*1024))
	replies := make(chan benchmarkReply, 512)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for response := range replies {
			if wait := time.Until(response.sendAt); wait > 0 {
				time.Sleep(wait)
			}
			if _, err := conn.Write(response.data); err != nil {
				return
			}
		}
	}()
	defer func() {
		close(replies)
		<-writerDone
	}()
	network, _ := getNetwork(BitcoinMainnet)
	features, _ := json.Marshal(map[string]string{"genesis_hash": network.genesis})
	subscribed := false
	calls := 0
	response := func(request benchmarkRequest) benchmarkResponse {
		var result json.RawMessage
		switch request.Method {
		case "server.version":
			result = json.RawMessage("[\"mock-electrum\",\"1.4\"]")
		case "server.features":
			result = features
		case subscribeMethod:
			subscribed = true
			result = json.RawMessage("null")
		case "blockchain.scripthash.get_balance":
			result = fixtureBalance
			calls++
		case "blockchain.scripthash.listunspent":
			result = fixtureUTXO
			calls++
		case "blockchain.transaction.get":
			result = rawTx
			calls++
		default:
			result = json.RawMessage("null")
		}
		return benchmarkResponse{ID: request.ID, Result: result}
	}

	nextEvent := 32
	for {
		line, err := reader.ReadSlice('\n')
		if err != nil {
			return
		}
		var payload []byte
		if line[0] == '[' {
			var requests []benchmarkRequest
			if err := json.Unmarshal(line, &requests); err != nil {
				return
			}
			outcomes := make([]benchmarkResponse, len(requests))
			for i, request := range requests {
				outcomes[i] = response(request)
			}
			payload, err = json.Marshal(outcomes)
		} else {
			var request benchmarkRequest
			if err := json.Unmarshal(line, &request); err != nil {
				return
			}
			payload, err = json.Marshal(response(request))
		}
		if err != nil {
			return
		}
		payload = append(payload, '\n')
		if subscribed && calls >= nextEvent {
			params, _ := json.Marshal([2]any{hash, fmt.Sprintf("%064x", calls)})
			event, _ := json.Marshal(struct {
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}{subscribeMethod, params})
			payload = append(append(payload, event...), '\n')
			nextEvent = calls + 32
		}
		select {
		case replies <- benchmarkReply{sendAt: time.Now().Add(delay), data: payload}:
		case <-writerDone:
			return
		}
	}
}

func benchmarkClient(b *testing.B, delay time.Duration, encrypted bool) (*Client, ScriptHash) {
	b.Helper()
	conn, other := net.Pipe()
	b.Cleanup(func() { _ = other.Close() })
	cfg := Config{KeepAliveInterval: -1, MaxPendingUpdates: 8_192}
	var server net.Conn = other
	if encrypted {
		certificate, roots := testCertificate(b)
		cfg.TLSConfig = &tls.Config{RootCAs: roots}
		server = tls.Server(other, &tls.Config{Certificates: []tls.Certificate{certificate}})
	}
	network, _ := getNetwork(BitcoinMainnet)
	script, err := network.script(testAddressA)
	if err != nil {
		b.Fatal(err)
	}
	hash := ScriptHashFromScript(script)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		benchmarkServer(server, hash, delay)
	}()
	cfg.DialContext = func(context.Context, string, string) (net.Conn, error) { return conn, nil }
	client, err := Dial(context.Background(), "electrum.test:50001", cfg)
	if err != nil {
		b.Fatal(err)
	}
	consumed := make(chan struct{})
	go func() {
		defer close(consumed)
		for range client.Updates() {
		}
	}()
	b.Cleanup(func() {
		_ = client.Close()
		<-finished
		<-consumed
	})
	results, err := client.SubscribeAddresses(context.Background(), testAddressA)
	if err != nil || len(results) != 1 || results[0].Err != nil {
		b.Fatalf("subscribe: %+v, %v", results, err)
	}
	return client, hash
}

func BenchmarkRPC(b *testing.B) {
	for _, transportMode := range []string{"PlainPipe", "TLSPipe"} {
		for _, delay := range []time.Duration{0, 20 * time.Millisecond, 80 * time.Millisecond} {
			for _, workload := range []string{"Mixed", "Raw32KiB"} {
				for _, depth := range []int{1, 8, 32, 128} {
					b.Run(fmt.Sprintf("%s/RTT_%s/%s/Depth_%d", transportMode, delay, workload, depth), func(b *testing.B) {
						client, hash := benchmarkClient(b, delay, transportMode == "TLSPipe")
						benchmarkParallel(b, depth, func(index int) error {
							if workload == "Raw32KiB" {
								_, err := client.RawTransaction(context.Background(), "benchmark")
								return err
							}
							if index%2 == 0 {
								_, err := client.BalanceByScriptHash(context.Background(), hash)
								return err
							}
							_, err := client.ListUnspentByScriptHash(context.Background(), hash)
							return err
						})
						if err := client.UpdatesErr(); err != nil {
							b.Fatal(err)
						}
					})
				}
			}
		}
	}
}

func BenchmarkBatch32(b *testing.B) {
	client, hash := benchmarkClient(b, 0, false)
	balances := make([]Balance, 32)
	calls := make([]BatchCall, len(balances))
	for i := range calls {
		calls[i] = BatchCall{
			Method: "blockchain.scripthash.get_balance", Params: [1]ScriptHash{hash}, Result: &balances[i],
		}
	}
	benchmarkParallel(b, 1, func(int) error {
		outcomes, err := client.Batch(context.Background(), calls)
		if err != nil {
			return err
		}
		for _, outcome := range outcomes {
			if outcome != nil {
				return outcome
			}
		}
		return nil
	})
	b.ReportMetric(32*float64(b.N)/b.Elapsed().Seconds(), "rpc/s")
}

func benchmarkParallel(b *testing.B, depth int, call func(int) error) {
	b.Helper()
	const sampleCount = 256
	samples := make([][]time.Duration, depth)
	for i := range samples {
		samples[i] = make([]time.Duration, 0, sampleCount)
	}
	var workers sync.WaitGroup
	workers.Add(depth)
	b.ReportAllocs()
	b.ResetTimer()
	for worker := 0; worker < depth; worker++ {
		go func() {
			defer workers.Done()
			sample := samples[worker]
			for i := worker; i < b.N; i += depth {
				start := time.Now()
				if err := call(i); err != nil {
					b.Error(err)
					break
				}
				elapsed := time.Since(start)
				if len(sample) < cap(sample) {
					sample = append(sample, elapsed)
				} else {
					sample[(i/depth)%cap(sample)] = elapsed
				}
			}
			samples[worker] = sample
		}()
	}
	workers.Wait()
	b.StopTimer()
	joined := make([]time.Duration, 0, depth*sampleCount)
	for _, sample := range samples {
		joined = append(joined, sample...)
	}
	if len(joined) == 0 {
		return
	}
	sort.Slice(joined, func(i, j int) bool { return joined[i] < joined[j] })
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "rpc/s")
	for _, quantile := range []int{50, 95, 99} {
		position := (quantile*len(joined)+99)/100 - 1
		b.ReportMetric(float64(joined[position].Nanoseconds())/1000, fmt.Sprintf("p%d_us", quantile))
	}
}
