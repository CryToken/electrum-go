package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"

	"github.com/crytoken/electrum-go"
)

func main() {
	endpoint := flag.String("endpoint", "127.0.0.1:50001", "Electrum server host:port")
	useTLS := flag.Bool("tls", false, "use TLS with certificate verification")
	network := flag.String("network", string(electrum.BitcoinMainnet), "chain network")
	flag.Parse()
	if flag.NArg() == 0 {
		log.Fatal("provide one or more addresses to monitor")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	client, err := electrum.Dial(ctx, *endpoint, electrum.Config{
		TLS: *useTLS, Network: electrum.Network(*network), Reconnect: true,
	})
	if err != nil {
		log.Print(err)
		return
	}
	defer client.Close()

	results, err := client.SubscribeAddresses(ctx, flag.Args()...)
	if err != nil {
		log.Print(err)
		return
	}
	for _, result := range results {
		if result.Err != nil {
			log.Printf("%s: %v", result.Address, result.Err)
			continue
		}
		fmt.Printf("%s initial status: %+v\n", result.Address, result.Status)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case event, open := <-client.Updates():
			if !open {
				log.Print(client.UpdatesErr())
				return
			}
			fmt.Printf("%s status: %+v (resynced: %t)\n", event.Address, event.Status, event.Resynced)
		}
	}
}
