package mqttclient

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/nberlee/mimirheim-victron-executor/internal/config"
)

func TestStartReturnsWhenTheBrokerIsUnreachable(t *testing.T) {
	cfg := config.Default()
	// Port 1 refuses connections, and paho keeps retrying in the background.
	cfg.MQTT.Broker = "tcp://127.0.0.1:1"
	cfg.MQTT.ConnectTimeout = config.Duration(200 * time.Millisecond)
	cfg.MQTT.ScheduleTopic = "mimir/strategy/schedule"

	c, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), func(Message) {})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Stop()

	done := make(chan error, 1)
	go func() { done <- c.Start(context.Background()) }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("an unreachable broker must not be fatal: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start blocked: the executor would never reach its fail-safe path after a reboot with the network down")
	}
	if c.Connected() {
		t.Error("the client reports a connection to a closed port")
	}
}

func TestTopicsAreSubscribedFromTheConfiguration(t *testing.T) {
	cfg := config.Default()
	cfg.MQTT.Broker = "tcp://127.0.0.1:1"
	cfg.MQTT.PricesTopic = "mimir/input/prices"
	c, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), func(Message) {})
	if err != nil {
		t.Fatal(err)
	}
	if got := len(c.Topics()); got != 3 {
		t.Errorf("subscribed to %d topics, want 3: %v", got, c.Topics())
	}
}
