// Package mqttclient subscribes to the Mimirheim topics and hands the raw
// messages to the service.
//
// It deliberately keeps no schedule state of its own: the retain flag and the
// arrival time travel with every message, because the service needs both to
// decide whether a payload without timestamps may be trusted.
package mqttclient

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"

	"github.com/nberlee/mimirheim-victron-executor/internal/config"
)

// Message is one received MQTT message.
type Message struct {
	Topic   string
	Payload []byte
	// Retained is true when the broker delivered the message from its
	// retained store, which happens on every (re)subscribe. Such a message
	// can be arbitrarily old, so its arrival time says nothing about its age.
	Retained bool
	// Received is when the message arrived.
	Received time.Time
}

// Client is a subscribing MQTT client.
type Client struct {
	log            *slog.Logger
	client         paho.Client
	topics         map[string]byte
	handler        func(Message)
	now            func() time.Time
	broker         string
	connectTimeout time.Duration

	mu             sync.Mutex
	connected      bool
	lastConnect    time.Time
	lastDisconnect time.Time
	lastError      string
}

// New builds a client. The handler is called for every message on every
// subscribed topic; it must not block for long.
func New(cfg config.Config, log *slog.Logger, handler func(Message)) (*Client, error) {
	if handler == nil {
		return nil, errors.New("handler is required")
	}
	password, err := cfg.ResolvedPassword()
	if err != nil {
		return nil, err
	}

	c := &Client{
		log:            log,
		topics:         map[string]byte{},
		handler:        handler,
		now:            time.Now,
		broker:         cfg.MQTT.Broker,
		connectTimeout: cfg.MQTT.ConnectTimeout.D(),
	}
	for _, t := range []string{cfg.MQTT.ScheduleTopic, cfg.MQTT.StatusTopic, cfg.MQTT.PricesTopic} {
		if t != "" {
			c.topics[t] = cfg.MQTT.QoS
		}
	}

	opts := paho.NewClientOptions().
		AddBroker(cfg.MQTT.Broker).
		SetClientID(cfg.MQTT.ClientID).
		SetCleanSession(true).
		SetKeepAlive(cfg.MQTT.KeepAlive.D()).
		SetConnectTimeout(cfg.MQTT.ConnectTimeout.D()).
		SetAutoReconnect(true).
		SetMaxReconnectInterval(time.Minute).
		SetConnectRetry(true).
		SetConnectRetryInterval(10 * time.Second).
		SetResumeSubs(false).
		SetOrderMatters(false)
	if cfg.MQTT.Username != "" {
		opts.SetUsername(cfg.MQTT.Username)
		opts.SetPassword(password)
	}
	if needsTLS(cfg.MQTT.Broker) {
		tlsCfg, err := buildTLS(cfg.MQTT.TLS)
		if err != nil {
			return nil, err
		}
		opts.SetTLSConfig(tlsCfg)
	}

	opts.SetDefaultPublishHandler(func(_ paho.Client, m paho.Message) {
		c.handler(Message{
			Topic:    m.Topic(),
			Payload:  m.Payload(),
			Retained: m.Retained(),
			Received: c.now().UTC(),
		})
	})
	opts.SetOnConnectHandler(func(pc paho.Client) {
		c.setConnected(true)
		c.log.Info("mqtt connected", "broker", cfg.MQTT.Broker, "client_id", cfg.MQTT.ClientID)
		// Subscriptions are re-established on every connect. That also
		// re-delivers the retained schedule, which is exactly what a restart
		// needs; the freshness checks decide whether it may be used.
		if token := pc.SubscribeMultiple(c.topics, nil); token.Wait() && token.Error() != nil {
			c.setError(fmt.Sprintf("subscribe: %v", token.Error()))
			c.log.Error("mqtt subscribe failed", "error", token.Error())
			return
		}
		for t := range c.topics {
			c.log.Info("mqtt subscribed", "topic", t, "qos", cfg.MQTT.QoS)
		}
	})
	opts.SetConnectionLostHandler(func(_ paho.Client, err error) {
		c.setConnected(false)
		c.setError(fmt.Sprintf("connection lost: %v", err))
		c.log.Warn("mqtt connection lost", "error", err)
	})

	c.client = paho.NewClient(opts)
	return c, nil
}

// Start connects to the broker.
//
// With connect retry enabled, paho's Connect token does not complete until
// the connection is up or the client is stopped, so the wait is bounded by
// the configured connect timeout. A broker that is not reachable yet is not
// an error: the client keeps retrying in the background while the executor
// runs its fail-safe path. This matters after a GX reboot, where the network
// may come up later than this service and the schedule that is still in the
// settings has to be failed closed in the meantime.
func (c *Client) Start(ctx context.Context) error {
	token := c.client.Connect()
	timeout := time.NewTimer(c.connectTimeout)
	defer timeout.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timeout.C:
		c.log.Warn("broker not reachable yet; retrying in the background",
			"broker", c.broker, "waited", c.connectTimeout.String())
		return nil
	case <-tokenDone(token):
	}
	if err := token.Error(); err != nil {
		c.setError(err.Error())
		return fmt.Errorf("connect to broker: %w", err)
	}
	return nil
}

// Stop disconnects from the broker.
func (c *Client) Stop() {
	if c.client.IsConnectionOpen() {
		c.client.Disconnect(500)
	}
}

// Connected reports whether the connection is up.
func (c *Client) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected
}

// Status reports the connection state for the HTTP endpoint.
func (c *Client) Status() (connected bool, lastConnect, lastDisconnect time.Time, lastError string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected, c.lastConnect, c.lastDisconnect, c.lastError
}

// Topics returns the subscribed topics.
func (c *Client) Topics() []string {
	out := make([]string, 0, len(c.topics))
	for t := range c.topics {
		out = append(out, t)
	}
	return out
}

func (c *Client) setConnected(v bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.connected = v
	if v {
		c.lastConnect = time.Now().UTC()
		c.lastError = ""
	} else {
		c.lastDisconnect = time.Now().UTC()
	}
}

func (c *Client) setError(msg string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastError = msg
}

func tokenDone(t paho.Token) <-chan struct{} { return t.Done() }

// needsTLS reports whether the broker URL asks for an encrypted connection.
func needsTLS(broker string) bool {
	scheme := strings.ToLower(broker)
	for _, p := range []string{"ssl://", "tls://", "mqtts://", "wss://"} {
		if strings.HasPrefix(scheme, p) {
			return true
		}
	}
	return false
}

// buildTLS assembles the TLS configuration.
func buildTLS(cfg config.TLS) (*tls.Config, error) {
	out := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: cfg.InsecureSkipVerify} //nolint:gosec // opt-in only
	if cfg.CAFile != "" {
		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read mqtt.tls.ca_file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("mqtt.tls.ca_file %s contains no certificate", cfg.CAFile)
		}
		out.RootCAs = pool
	}
	if (cfg.CertFile == "") != (cfg.KeyFile == "") {
		return nil, errors.New("mqtt.tls.cert_file and mqtt.tls.key_file must be set together")
	}
	if cfg.CertFile != "" {
		pair, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load mqtt client certificate: %w", err)
		}
		out.Certificates = []tls.Certificate{pair}
	}
	return out, nil
}
