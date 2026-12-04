package electrum

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

const ClientName = "electrum-go/1.0"

var (
	ErrWrongNetwork = errors.New("electrum: server serves a different network")
	ErrVersion      = errors.New("electrum: unsupported protocol version")
)

// Config controls connections and resource limits. A zero Config uses Bitcoin mainnet over TCP.
type Config struct {
	Network Network
	TLS     bool
	// TLSConfig enables TLS and is cloned before use. Default TLS verifies the host and certificate.
	TLSConfig *tls.Config
	// DialContext optionally supplies the underlying TCP connection, for example through a proxy.
	DialContext func(ctx context.Context, network, address string) (net.Conn, error)

	DialTimeout       time.Duration // defaults to 7 seconds, including protocol negotiation
	RequestTimeout    time.Duration // defaults to 30 seconds, including admission
	WriteTimeout      time.Duration // defaults to 10 seconds
	KeepAliveInterval time.Duration // defaults to one minute, negative disables pings

	MaxInFlight       int // defaults to 256 individual RPC requests
	MaxFrameBytes     int // defaults to 8 MiB, including the newline
	MaxSubscriptions  int // defaults to 10,000 addresses
	MaxPendingUpdates int // defaults to 1,024 queued subscription events

	MaxProtocolVersion string // defaults to 1.6, minimum supported version is 1.4
	// Reconnect retries the same endpoint and restores address subscriptions.
	// Calls made while disconnected return ErrReconnecting. In-flight RPCs are never replayed.
	Reconnect bool
}

// ServerInfo describes the current server and negotiated connection.
type ServerInfo struct {
	Software        string
	ProtocolVersion string
	GenesisHash     string
}

// Client is safe for concurrent use. Create a client with Dial and close it when done.
type Client struct {
	config  Config
	address string
	network networkParams
	max     protocolVersion

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	mu      sync.RWMutex
	session *transport

	subscriptionOp chan struct{}
	subscriptions  *subscriptionHub
}

// Dial connects, negotiates the Electrum protocol and checks the server's genesis hash.
// The context controls connection setup. Use Close to end the client's lifetime.
func Dial(ctx context.Context, address string, config Config) (*Client, error) {
	config, network, maxVersion, err := normalizeConfig(config)
	if err != nil {
		return nil, err
	}
	lifetime, cancel := context.WithCancel(context.Background())
	c := &Client{
		config: config, address: address, network: network, max: maxVersion,
		ctx: lifetime, cancel: cancel, done: make(chan struct{}),
		subscriptionOp: make(chan struct{}, 1),
		subscriptions:  newSubscriptionHub(config.MaxSubscriptions, config.MaxPendingUpdates),
	}
	session, err := c.connect(ctx)
	if err != nil {
		cancel()
		return nil, err
	}
	c.session = session
	c.subscriptions.resume(session, false)
	go c.subscriptions.deliver()
	go c.supervise(session)
	return c, nil
}

func normalizeConfig(cfg Config) (Config, networkParams, protocolVersion, error) {
	if cfg.Network == "" {
		cfg.Network = BitcoinMainnet
	}
	network, err := getNetwork(cfg.Network)
	if err != nil {
		return cfg, network, protocolVersion{}, err
	}
	if cfg.TLSConfig != nil {
		cfg.TLS = true
		cfg.TLSConfig = cfg.TLSConfig.Clone()
	}
	if cfg.DialContext == nil {
		dialer := &net.Dialer{KeepAlive: 30 * time.Second}
		cfg.DialContext = dialer.DialContext
	}
	for _, option := range []struct {
		value        *time.Duration
		defaultValue time.Duration
	}{
		{&cfg.DialTimeout, 7 * time.Second},
		{&cfg.RequestTimeout, 30 * time.Second},
		{&cfg.WriteTimeout, 10 * time.Second},
	} {
		if *option.value < 0 {
			return cfg, network, protocolVersion{}, errors.New("electrum: negative timeout")
		}
		if *option.value == 0 {
			*option.value = option.defaultValue
		}
	}
	if cfg.KeepAliveInterval == 0 {
		cfg.KeepAliveInterval = time.Minute
	}
	for _, option := range []struct {
		value        *int
		defaultValue int
	}{
		{&cfg.MaxInFlight, 256},
		{&cfg.MaxFrameBytes, 8 << 20},
		{&cfg.MaxSubscriptions, 10_000},
		{&cfg.MaxPendingUpdates, 1024},
	} {
		if *option.value < 0 {
			return cfg, network, protocolVersion{}, errors.New("electrum: negative resource limit")
		}
		if *option.value == 0 {
			*option.value = option.defaultValue
		}
	}
	if cfg.MaxProtocolVersion == "" {
		cfg.MaxProtocolVersion = "1.6"
	}
	version, err := parseVersion(cfg.MaxProtocolVersion)
	if err != nil || version.less(minProtocol) || maxProtocol.less(version) {
		return cfg, network, version, fmt.Errorf("%w: %q", ErrVersion, cfg.MaxProtocolVersion)
	}
	return cfg, network, version, nil
}

type protocolVersion [3]int

var (
	minProtocol         = protocolVersion{1, 4}
	maxProtocol         = protocolVersion{1, 6}
	unsubscribeProtocol = protocolVersion{1, 4, 2}
)

func parseVersion(value string) (protocolVersion, error) {
	parts := strings.Split(value, ".")
	var version protocolVersion
	if len(parts) < 2 || len(parts) > len(version) {
		return version, ErrVersion
	}
	for i, word := range parts {
		if len(word) == 0 || strings.IndexFunc(word, func(r rune) bool { return r < '0' || r > '9' }) != -1 {
			return version, ErrVersion
		}
		n, err := strconv.Atoi(word)
		if err != nil {
			return version, ErrVersion
		}
		version[i] = n
	}
	return version, nil
}

func (v protocolVersion) less(other protocolVersion) bool {
	for i := range v {
		if v[i] != other[i] {
			return v[i] < other[i]
		}
	}
	return false
}

func (c *Client) connect(ctx context.Context) (*transport, error) {
	ctx, cancel := context.WithTimeout(ctx, c.config.DialTimeout)
	defer cancel()
	clientTLS := c.config.TLSConfig
	if c.config.TLS {
		if clientTLS == nil {
			clientTLS = &tls.Config{MinVersion: tls.VersionTLS12}
		} else {
			clientTLS = clientTLS.Clone()
		}
		if clientTLS.ServerName == "" {
			host, _, err := net.SplitHostPort(c.address)
			if err != nil {
				return nil, fmt.Errorf("electrum: TLS address: %w", err)
			}
			clientTLS.ServerName = host
		}
	}
	conn, err := c.config.DialContext(ctx, "tcp", c.address)
	if err != nil {
		return nil, fmt.Errorf("electrum: dial %s: %w", c.address, err)
	}
	if c.config.TLS {
		tlsConn := tls.Client(conn, clientTLS)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("electrum: TLS handshake: %w", err)
		}
		conn = tlsConn
	}
	session := newTransport(conn, c.config, c.subscriptions.notify)
	if err := c.negotiate(ctx, session); err != nil {
		session.fail(err)
		session.wg.Wait()
		return nil, err
	}
	return session, nil
}

func (c *Client) negotiate(ctx context.Context, session *transport) error {
	var versions []string
	if err := session.call(ctx, "server.version", []any{ClientName, [2]string{"1.4", c.config.MaxProtocolVersion}}, &versions); err != nil {
		return err
	}
	if len(versions) != 2 {
		return fmt.Errorf("%w: server.version returned %d fields", ErrProtocol, len(versions))
	}
	version, err := parseVersion(versions[1])
	if err != nil || version.less(minProtocol) || c.max.less(version) {
		return fmt.Errorf("%w: server selected %q", ErrVersion, versions[1])
	}
	var features struct {
		GenesisHash string `json:"genesis_hash"`
	}
	if err := session.call(ctx, "server.features", nil, &features); err != nil {
		return err
	}
	if !strings.EqualFold(features.GenesisHash, c.network.genesis) {
		return fmt.Errorf("%w: expected %s, got %q", ErrWrongNetwork, c.network.genesis, features.GenesisHash)
	}
	session.info = ServerInfo{Software: versions[0], ProtocolVersion: versions[1], GenesisHash: c.network.genesis}
	session.version = version
	return nil
}

// Network returns the selected chain network.
func (c *Client) Network() Network {
	return c.config.Network
}

// ServerInfo returns information about the current connection.
func (c *Client) ServerInfo() (ServerInfo, error) {
	session, err := c.current()
	if err != nil {
		return ServerInfo{}, err
	}
	return session.info, nil
}

// Done closes when the client has stopped. It stays open during automatic reconnection.
func (c *Client) Done() <-chan struct{} {
	return c.done
}

// Close stops the client and releases its connection and background goroutines.
func (c *Client) Close() error {
	c.cancel()
	<-c.done
	return nil
}

func (c *Client) current() (*transport, error) {
	if c.ctx.Err() != nil {
		return nil, ErrClosed
	}
	c.mu.RLock()
	session := c.session
	c.mu.RUnlock()
	if err := session.connectionError(); err != nil {
		if c.config.Reconnect {
			return nil, ErrReconnecting
		}
		return nil, err
	}
	return session, nil
}

func (c *Client) supervise(session *transport) {
	defer close(c.done)
	for {
		err := c.waitSession(session)
		session.fail(err)
		session.wg.Wait()
		if c.ctx.Err() != nil || !c.config.Reconnect {
			c.subscriptions.stop(err)
			<-c.subscriptions.done
			return
		}
		session = c.reconnect()
		if session == nil {
			c.subscriptions.stop(ErrClosed)
			<-c.subscriptions.done
			return
		}
	}
}

func (c *Client) waitSession(session *transport) error {
	var ticks <-chan time.Time
	if c.config.KeepAliveInterval > 0 {
		ticker := time.NewTicker(c.config.KeepAliveInterval)
		defer ticker.Stop()
		ticks = ticker.C
	}
	for {
		select {
		case <-c.ctx.Done():
			return ErrClosed
		case <-session.done:
			return session.err
		case <-ticks:
			ctx, cancel := context.WithTimeout(c.ctx, c.config.RequestTimeout)
			err := session.call(ctx, "server.ping", nil, nil)
			cancel()
			if err != nil {
				if c.ctx.Err() != nil {
					return ErrClosed
				}
				return fmt.Errorf("%w: heartbeat: %w", ErrDisconnected, err)
			}
		}
	}
}

func (c *Client) reconnect() *transport {
	delay := 100 * time.Millisecond
	for {
		timer := time.NewTimer(delay)
		select {
		case <-c.ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}

		session, err := c.connect(c.ctx)
		if err == nil {
			err = c.restoreSession(session)
			if err == nil {
				return session
			}
			session.fail(err)
			session.wg.Wait()
		}
		delay = min(2*delay, 10*time.Second)
	}
}

func (c *Client) requestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= c.config.RequestTimeout {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, c.config.RequestTimeout)
}

// Call invokes an Electrum RPC. Pass a pointer to decode the result or nil to ignore it.
func (c *Client) Call(ctx context.Context, method string, params any, result any) error {
	if method == "" {
		return errors.New("electrum: RPC method is empty")
	}
	session, err := c.current()
	if err != nil {
		return err
	}
	ctx, cancel := c.requestContext(ctx)
	defer cancel()
	return session.call(ctx, method, params, result)
}

func (t *transport) call(ctx context.Context, method string, params, result any) error {
	var outcomes [1]rpcOutcome
	if err := t.run(ctx, []rpcRequest{{method: method, params: params}}, outcomes[:], false); err != nil {
		return err
	}
	return decodeResult(method, outcomes[0], result)
}

func decodeResult(method string, response rpcOutcome, destination any) error {
	if response.err != nil {
		return fmt.Errorf("electrum: %s: %w", method, response.err)
	}
	if destination == nil {
		return nil
	}
	if err := json.Unmarshal(response.result, destination); err != nil {
		return fmt.Errorf("%w: decode %s: %w", ErrProtocol, method, err)
	}
	return nil
}

// BatchCall defines one request in a JSON-RPC batch. Result follows the same contract as Call.
type BatchCall struct {
	Method string
	Params any
	Result any
}

// Batch sends calls as one JSON-RPC batch. Returned errors correspond to the original input order.
// A top-level error indicates failure before the batch could be submitted.
func (c *Client) Batch(ctx context.Context, calls []BatchCall) ([]error, error) {
	if len(calls) == 0 {
		return nil, nil
	}
	if len(calls) > c.config.MaxInFlight {
		return nil, ErrBatchTooLarge
	}
	session, err := c.current()
	if err != nil {
		return nil, err
	}
	requests := make([]rpcRequest, len(calls))
	for i, call := range calls {
		if call.Method == "" {
			return nil, fmt.Errorf("electrum: batch RPC method at index %d is empty", i)
		}
		requests[i] = rpcRequest{method: call.Method, params: call.Params}
	}
	ctx, cancel := c.requestContext(ctx)
	defer cancel()
	outcomes := make([]rpcOutcome, len(requests))
	if err := session.run(ctx, requests, outcomes, true); err != nil {
		return nil, err
	}
	results := make([]error, len(calls))
	for i, outcome := range outcomes {
		results[i] = decodeResult(calls[i].Method, outcome, calls[i].Result)
	}
	return results, nil
}
