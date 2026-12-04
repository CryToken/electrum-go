# electrum-go

A concurrent Go client for Bitcoin and Litecoin Electrum servers. The client multiplexes
RPCs and address subscriptions over one TCP or TLS connection and negotiates Electrum
protocol 1.4 through 1.6.

```sh
go get github.com/crytoken/electrum-go
```

## Query a server

```go
client, err := electrum.Dial(ctx, "electrum.example.com:50002", electrum.Config{
    Network: electrum.BitcoinMainnet,
    TLS:     true,
})
if err != nil {
    return err
}
defer client.Close()

balance, err := client.Balance(ctx, address)
if err != nil {
    return err
}

fmt.Println(balance.Confirmed, balance.Unconfirmed)
```

The same client can serve concurrent goroutines. The typed API also provides history,
UTXOs, raw and verbose transactions, block headers, and transaction broadcast. Use
`ScriptHashForAddress` once and pass the result to `BalanceByScriptHash`,
`HistoryByScriptHash`, or `ListUnspentByScriptHash` for repeated lookups.
`Call` accepts arbitrary RPC methods. `Batch` sends a JSON-RPC array and
returns individual errors in input order.

## Watch many addresses

```go
initial, err := client.SubscribeAddresses(ctx, addresses...)
if err != nil {
    return err
}
for _, result := range initial {
    if result.Err != nil {
        log.Printf("subscribe %s: %v", result.Address, result.Err)
        continue
    }
    log.Printf("initial %s = %+v", result.Address, result.Status)
}

for {
    select {
    case <-ctx.Done():
        return ctx.Err()
    case event, ok := <-client.Updates():
        if !ok {
            return client.UpdatesErr()
        }
        log.Printf("update %s = %+v (resynced: %t)", event.Address, event.Status, event.Resynced)
    }
}
```

Use `client.UnsubscribeAddresses(ctx, addressesToRemove...)` from the consumer or
another goroutine. Once local removal is committed, queued events for those addresses
are discarded and the channel can no longer deliver their updates. A later subscribe
starts a new registration. A server cleanup error leaves the local removal in effect.
Protocol 1.4 and 1.4.1 use local removal because they have no unsubscribe RPC.

`Status.HasHistory` distinguishes a server's `null` status from a hash. The initial
status comes back in the subscription result. Subsequent changes share the same channel.
If the consumer falls behind and fills `MaxPendingUpdates`, the stream closes with
`ErrSlowSubscriber` and ordinary RPCs can continue.

Set `Config.Reconnect` to restore active subscriptions after a network interruption.
A `Resynced` event carries the current status for each restored address. Refresh any
derived state you need after a gap. In-flight RPCs fail on disconnect and are never
replayed. `Broadcast` returns `ErrBroadcastUnknown` if the server may have received
the transaction but the client cannot determine the result.

Run the subscription example against a local server.

```sh
go run ./test -endpoint 127.0.0.1:50001 ADDRESS_1 ADDRESS_2
```

## Migrate from v0

- Use `Dial` and `Close` to manage the connection. For a custom socket or proxy, supply
  `Config.DialContext`. Read the selected network via `Network()`.
- Use `client.Updates()` in place of `ListenForNotification`.
- Prefer context-aware `Balance`, `History`, `RawTransaction`, `VerboseTransaction`
  and `Ping`. The original query methods remain available as compatibility wrappers.

## Verify and benchmark

```sh
go test -race ./...
go test -run '^$' -bench 'BenchmarkRPC/PlainPipe/RTT_20ms/Mixed|BenchmarkBatch32' -benchmem -count=5
```

The in-process fixture measures successful RPC/s and sampled p50/p95/p99 latency.
`BenchmarkRPC` varies concurrent requests, encryption, response sizes, and simulated
RTT. The mixed workload runs balance and UTXO calls while receiving address updates.
`BenchmarkBatch32` reports throughput per RPC and latency per 32-request batch.
Allocation counts include the in-process server fixture.

To run the smoke test against an Electrum server, set `ELECTRUM_TEST_ENDPOINT` and
`ELECTRUM_TEST_ADDRESS`. Set `ELECTRUM_TEST_TLS=1` for TLS and
`ELECTRUM_TEST_NETWORK=litecoin` for a Litecoin mainnet server.

```sh
ELECTRUM_TEST_ENDPOINT=127.0.0.1:50001 ELECTRUM_TEST_ADDRESS=ADDRESS \
  go test -run TestIntegrationElectrum -v
```

### Local comparison

Five runs of 8,192 operations per client over one loopback TCP connection, with 32
RPCs in flight and one address generating updates. Go 1.27.4, Linux/amd64, Intel
Core i3-10105. Figures are medians across the runs. Allocations include the fixture.

| Client | History RPC/s | History p99 | Balance/UTXO RPC/s | Balance/UTXO p99 |
| --- | ---: | ---: | ---: | ---: |
| electrum-go | 79,189 | 1.53 ms | 63,802 | 2.35 ms |
| zauberhaus/go-electrum v1.2.4 | 52,268 | 3.17 ms | 58,976 | 1.86 ms |
| BitBoxSwiss/block-client-go c13ff650e8b3 | 41,891 | 3.22 ms | unavailable in client API | unavailable in client API |

With 20 ms of simulated RTT and 32 requests in flight, the mixed workload measured
about 1,500 RPC/s, close to the 1,600 RPC/s implied by that concurrency and latency.
