package electrum

import (
	"context"
	"encoding/json"
	"strings"
)

// ElectrumClient is the original name of Client.
type ElectrumClient = Client

// NewElectrumClient opens an unencrypted connection.
// Deprecated: use Dial with a context and explicit transport configuration.
func NewElectrumClient(address, network string) (*ElectrumClient, error) {
	return Dial(context.Background(), address, Config{Network: Network(strings.ToLower(network))})
}

// GetBalance looks up an address using the client's default request timeout.
// Deprecated: use Balance with a context.
func (c *Client) GetBalance(address string) (int64, int64, error) {
	balance, err := c.Balance(context.Background(), address)
	return balance.Confirmed, balance.Unconfirmed, err
}

// GetTxHistory looks up an address using the client's default request timeout.
// Deprecated: use History with a context.
func (c *Client) GetTxHistory(address string) ([]TxHistory, string, error) {
	history, err := c.History(context.Background(), address)
	if err != nil {
		return nil, "", err
	}
	return history, address, nil
}

// GetTx fetches a transaction. Raw responses are returned in Tx.Hex.
// Deprecated: use RawTransaction or VerboseTransaction with a context.
func (c *Client) GetTx(txid string, verbose bool) (*Tx, error) {
	if verbose {
		return c.VerboseTransaction(context.Background(), txid)
	}
	raw, err := c.RawTransaction(context.Background(), txid)
	if err != nil {
		return nil, err
	}
	return &Tx{Txid: txid, Hex: raw}, nil
}

// SendPing sends a ping and checks the response.
// Deprecated: use Ping with a context.
func (c *Client) SendPing() error {
	return c.Ping(context.Background())
}

// Subscribe registers an address and returns its initial status.
// Deprecated: use SubscribeAddresses with a context and consume Updates.
func (c *Client) Subscribe(address string) (string, string, error) {
	results, err := c.SubscribeAddresses(context.Background(), address)
	if err != nil {
		return "", "", err
	}
	return string(results[0].ScriptHash), results[0].Status.Hash, results[0].Err
}

// ElectrumRequest is the legacy JSON-RPC request shape.
type ElectrumRequest struct {
	ID      int    `json:"id"`
	Method  string `json:"method"`
	Params  []any  `json:"params"`
	Jsonrpc string `json:"jsonrpc"`
}

// ElectrumResponse is the legacy JSON-RPC response shape.
type ElectrumResponse struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *ElectrumError  `json:"error,omitempty"`
}

type ElectrumError = RPCError
