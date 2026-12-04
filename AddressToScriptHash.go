package electrum

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/base58"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"

	ltcchaincfg "github.com/ltcsuite/ltcd/chaincfg"
	"github.com/ltcsuite/ltcd/ltcutil"
	ltctxscript "github.com/ltcsuite/ltcd/txscript"
)

// Network identifies the chain an Electrum server and its addresses belong to.
type Network string

const (
	BitcoinMainnet  Network = "bitcoin"
	BitcoinTestnet  Network = "bitcoin-testnet"
	BitcoinRegtest  Network = "bitcoin-regtest"
	BitcoinSignet   Network = "bitcoin-signet"
	LitecoinMainnet Network = "litecoin"
	LitecoinTestnet Network = "litecoin-testnet"
	LitecoinRegtest Network = "litecoin-regtest"
)

type networkParams struct {
	bitcoin  *chaincfg.Params
	litecoin *ltcchaincfg.Params
	genesis  string
}

func getNetwork(network Network) (networkParams, error) {
	var bitcoin *chaincfg.Params
	var litecoin *ltcchaincfg.Params
	switch network {
	case BitcoinMainnet:
		bitcoin = &chaincfg.MainNetParams
	case BitcoinTestnet:
		bitcoin = &chaincfg.TestNet3Params
	case BitcoinRegtest:
		bitcoin = &chaincfg.RegressionNetParams
	case BitcoinSignet:
		bitcoin = &chaincfg.SigNetParams
	case LitecoinMainnet:
		litecoin = &ltcchaincfg.MainNetParams
	case LitecoinTestnet:
		litecoin = &ltcchaincfg.TestNet4Params
	case LitecoinRegtest:
		litecoin = &ltcchaincfg.RegressionNetParams
	default:
		return networkParams{}, fmt.Errorf("electrum: unsupported network %q", network)
	}
	if bitcoin != nil {
		return networkParams{bitcoin: bitcoin, genesis: bitcoin.GenesisHash.String()}, nil
	}
	return networkParams{litecoin: litecoin, genesis: litecoin.GenesisHash.String()}, nil
}

func (n networkParams) script(address string) ([]byte, error) {
	if n.bitcoin != nil {
		decoded, err := btcutil.DecodeAddress(address, n.bitcoin)
		if err != nil {
			return nil, fmt.Errorf("electrum: decode Bitcoin address: %w", err)
		}
		if !decoded.IsForNet(n.bitcoin) {
			return nil, ErrWrongNetwork
		}
		return txscript.PayToAddrScript(decoded)
	}
	decoded, err := ltcutil.DecodeAddress(address, n.litecoin)
	if err != nil {
		// Litecoin Core also accepts the original Bitcoin P2SH version bytes.
		legacy := chaincfg.TestNet3Params.ScriptHashAddrID
		if n.litecoin == &ltcchaincfg.MainNetParams {
			legacy = chaincfg.MainNetParams.ScriptHashAddrID
		}
		payload, version, checksumErr := base58.CheckDecode(address)
		if checksumErr != nil || version != legacy || len(payload) != 20 {
			return nil, fmt.Errorf("electrum: decode Litecoin address: %w", err)
		}
		decoded, err = ltcutil.NewAddressScriptHashFromHash(payload, n.litecoin)
		if err != nil {
			return nil, err
		}
	}
	if !decoded.IsForNet(n.litecoin) {
		return nil, ErrWrongNetwork
	}
	return ltctxscript.PayToAddrScript(decoded)
}

// ScriptHash is the lowercase Electrum hex encoding of a reversed SHA-256 script hash.
type ScriptHash string

// ScriptHashFromScript computes the Electrum identifier for a locking script.
func ScriptHashFromScript(script []byte) ScriptHash {
	hash := sha256.Sum256(script)
	for i, j := 0, len(hash)-1; i < j; i, j = i+1, j-1 {
		hash[i], hash[j] = hash[j], hash[i]
	}
	return ScriptHash(hex.EncodeToString(hash[:]))
}

// ScriptForAddress returns the locking script for an address on the client's network.
func (c *Client) ScriptForAddress(address string) ([]byte, error) {
	return c.network.script(address)
}

// ScriptHashForAddress computes a script hash using the client's network.
func (c *Client) ScriptHashForAddress(address string) (ScriptHash, error) {
	script, err := c.ScriptForAddress(address)
	if err != nil {
		return "", err
	}
	return ScriptHashFromScript(script), nil
}

// AddressToScriptHash converts a Bitcoin or Litecoin mainnet address.
// Use Client.ScriptHashForAddress to select the network explicitly.
func AddressToScriptHash(address string) (string, error) {
	bitcoin, _ := getNetwork(BitcoinMainnet)
	script, bitcoinErr := bitcoin.script(address)
	if bitcoinErr != nil {
		litecoin, _ := getNetwork(LitecoinMainnet)
		var err error
		script, err = litecoin.script(address)
		if err != nil {
			return "", fmt.Errorf("electrum: unsupported mainnet address: %w", bitcoinErr)
		}
	}
	return string(ScriptHashFromScript(script)), nil
}
