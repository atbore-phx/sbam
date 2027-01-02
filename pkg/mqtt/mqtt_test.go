package mqtt

import (
	"context"
	crand "crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math"
	"math/big"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
	broker "github.com/mochi-mqtt/server/v2"
	brokerauth "github.com/mochi-mqtt/server/v2/hooks/auth"
	"github.com/mochi-mqtt/server/v2/listeners"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"sbam/src/utils"
)

const testTimeout = 5 * time.Second

type testBroker struct {
	server  *broker.Server
	address string
}

type receivedMessage struct {
	topic   string
	payload []byte
}

func TestNewReturnsNoopWhenDisabled(t *testing.T) {
	observed := withObservedLogger(t)

	client, err := New(Config{})
	require.NoError(t, err)

	noop, ok := client.(*Noop)
	require.True(t, ok)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	assert.NoError(t, noop.Connect(ctx))
	assert.NoError(t, noop.Publish(ctx, stateTopic(""), qosAtLeastOnce, true, []byte("payload")))
	assert.NoError(t, noop.Subscribe(ctx, stateTopic(""), qosAtLeastOnce, func(topic string, payload []byte) {}))
	assert.NoError(t, noop.Disconnect(ctx))
	assert.False(t, noop.IsConnected())
	assert.Zero(t, observed.Len())
}

func TestNoopMethodsNeverError(t *testing.T) {
	nop := NewNoop()
	require.NotNil(t, nop)

	t.Run("connect with nil context", func(t *testing.T) {
		assert.NoError(t, nop.Connect(nil))
	})

	t.Run("connect with cancelled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		assert.NoError(t, nop.Connect(ctx))
	})

	t.Run("disconnect with nil context", func(t *testing.T) {
		assert.NoError(t, nop.Disconnect(nil))
	})

	t.Run("publish with empty topic", func(t *testing.T) {
		assert.NoError(t, nop.Publish(context.Background(), "", 0, false, nil))
	})

	t.Run("publish with nil payload", func(t *testing.T) {
		assert.NoError(t, nop.Publish(context.Background(), "topic", 1, true, nil))
	})

	t.Run("subscribe with nil handler", func(t *testing.T) {
		assert.NoError(t, nop.Subscribe(context.Background(), "topic", 1, nil))
	})

	t.Run("subscribe with empty topic", func(t *testing.T) {
		assert.NoError(t, nop.Subscribe(context.Background(), "", 1, func(string, []byte) {}))
	})

	t.Run("is connected always false", func(t *testing.T) {
		assert.False(t, nop.IsConnected())
	})
}

func TestNoopOnConnectDoesNothing(t *testing.T) {
	nop := NewNoop()

	called := false
	nop.OnConnect(func() { called = true })
	assert.False(t, called, "OnConnect callback should not be invoked by Noop")
}

// f64 returns a pointer to the provided float64 value. Used to build test
// payloads where the production type is `*float64`.
func f64(v float64) *float64 { return &v }

// i16 returns a pointer to the provided int16 value. Test helper.
func i16(v int16) *int16 { return &v }

// b returns a pointer to the provided bool value. Test helper.
func b(v bool) *bool { return &v }

// (pointer helper functions are defined above with documentation)

func TestNormalizePrefix(t *testing.T) {
	assert.Equal(t, defaultTopicPrefix, normalizePrefix("   "))
	assert.Equal(t, "custom", normalizePrefix(" /custom/ "))
	assert.Equal(t, defaultTopicPrefix+"/state", stateTopic(" /// "))
	assert.Equal(t, "custom/error", errorTopic(" /custom/ "))
	assert.Equal(t, "custom/availability", availabilityTopic(" /custom/ "))
	assert.Equal(t, defaultTopicPrefix+"/cmd/+", CommandTopicFilter(" /// "))
	assert.Equal(t, "custom/cmd/+", CommandTopicFilter(" /custom/ "))
}

func TestPublishStateRoundTrip(t *testing.T) {
	address := reserveTCPAddress(t)
	broker := newTestBroker(t, address, nil)
	defer broker.Close()

	subscriber := mustConnectClient(t, Config{Enabled: true, Broker: "tcp://" + address, ClientID: "state-subscriber"})
	defer disconnectClient(t, subscriber)

	messages := make(chan receivedMessage, 1)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	require.NoError(t, subscriber.Subscribe(ctx, stateTopic(" "), qosAtLeastOnce, func(topic string, payload []byte) {
		messages <- receivedMessage{topic: topic, payload: payload}
	}))

	publisher := mustConnectClient(t, Config{Enabled: true, Broker: "tcp://" + address, ClientID: "state-publisher"})
	defer disconnectClient(t, publisher)

	PublishState(context.Background(), publisher, " / ", StatePayload{
		BatterySOCPct:      f64(42.5),
		BatteryCapacityWh:  f64(10000),
		ForecastTodayWh:    f64(5100),
		LastDecision:       "charge",
		LastDecisionReason: "forecast shortfall",
		Paused:             true,
	})

	message := waitForMessage(t, messages)
	assert.Equal(t, stateTopic(""), message.topic)

	var payload StatePayload
	require.NoError(t, json.Unmarshal(message.payload, &payload))
	require.NotNil(t, payload.BatterySOCPct)
	require.NotNil(t, payload.BatteryCapacityWh)
	require.NotNil(t, payload.ForecastTodayWh)
	assert.Equal(t, 42.5, *payload.BatterySOCPct)
	assert.Equal(t, 10000.0, *payload.BatteryCapacityWh)
	assert.Equal(t, 5100.0, *payload.ForecastTodayWh)
	assert.Equal(t, "charge", payload.LastDecision)
	assert.Equal(t, "forecast shortfall", payload.LastDecisionReason)
	assert.True(t, payload.Paused)
	assert.False(t, payload.Timestamp.IsZero())
}

func TestPublishAvailabilityRetained(t *testing.T) {
	address := reserveTCPAddress(t)
	broker := newTestBroker(t, address, nil)
	defer broker.Close()

	publisher := mustConnectClient(t, Config{Enabled: true, Broker: "tcp://" + address, ClientID: "availability-publisher"})
	defer disconnectClient(t, publisher)

	PublishAvailability(context.Background(), publisher, " /custom/ ", true)

	subscriber := mustConnectClient(t, Config{Enabled: true, Broker: "tcp://" + address, ClientID: "availability-subscriber"})
	defer disconnectClient(t, subscriber)

	messages := make(chan receivedMessage, 1)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	require.NoError(t, subscriber.Subscribe(ctx, availabilityTopic("custom"), qosAtLeastOnce, func(topic string, payload []byte) {
		messages <- receivedMessage{topic: topic, payload: payload}
	}))

	message := waitForMessage(t, messages)
	assert.Equal(t, availabilityTopic("custom"), message.topic)
	assert.Equal(t, "online", string(message.payload))
}

func TestReconnectAfterBrokerRestart(t *testing.T) {
	address := reserveTCPAddress(t)
	broker := newTestBroker(t, address, nil)
	// A closure, so the restarted broker is the one closed.
	defer func() { broker.Close() }()

	delayConnectHandler(t)
	client, err := New(Config{
		Enabled:  true,
		Broker:   "tcp://" + address,
		ClientID: "reconnect-client",
	})
	require.NoError(t, err)
	connected := make(chan struct{}, 2)
	client.OnConnect(func() { connected <- struct{}{} })
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	require.NoError(t, client.Connect(ctx))
	defer disconnectClient(t, client)

	// Crash only after the connect handler's publishes are acknowledged, so
	// nothing is left to re-send.
	select {
	case <-connected:
	case <-ctx.Done():
		require.FailNow(t, "connect handler did not finish")
	}

	broker.Crash()

	broker = newTestBroker(t, address, nil)

	assert.Eventually(t, func() bool {
		return client.IsConnected()
	}, 25*time.Second, 100*time.Millisecond)
	select {
	case <-connected:
	case <-time.After(testTimeout):
		require.FailNow(t, "connect handler did not finish after the reconnect")
	}

	subscriber := mustConnectClient(t, Config{Enabled: true, Broker: "tcp://" + address, ClientID: "reconnect-subscriber"})
	defer disconnectClient(t, subscriber)

	messages := make(chan receivedMessage, 1)
	ctx, cancel = context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	require.NoError(t, subscriber.Subscribe(ctx, stateTopic(""), qosAtLeastOnce, func(topic string, payload []byte) {
		messages <- receivedMessage{topic: topic, payload: payload}
	}))

	PublishState(context.Background(), client, "", StatePayload{
		BatterySOCPct:     f64(55),
		BatteryCapacityWh: f64(8000),
		ForecastTodayWh:   f64(3200),
		LastDecision:      "idle",
	})

	message := waitForMessage(t, messages)
	assert.Equal(t, stateTopic(""), message.topic)
}

func TestConnectFailsWithBadCredentials(t *testing.T) {
	address := reserveTCPAddress(t)
	ledger := &brokerauth.Ledger{
		Users: brokerauth.Users{
			"good": {
				Username: "good",
				Password: "secret",
				ACL: brokerauth.Filters{
					"#": brokerauth.ReadWrite,
				},
			},
		},
	}

	broker := newTestBroker(t, address, ledger)
	defer broker.Close()

	client, err := New(Config{
		Enabled:  true,
		Broker:   "tcp://" + address,
		ClientID: "bad-credentials",
		Username: "good",
		Password: "wrong",
	})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	err = client.Connect(ctx)
	assert.Error(t, err)

	// Disconnect to stop Paho's internal ConnectRetry loop before checking IsConnected.
	_ = client.Disconnect(context.Background())
	assert.False(t, client.IsConnected())
}

func TestPahoIsConnectedFalseWhileRetrying(t *testing.T) {
	client, err := NewPaho(Config{Enabled: true, Broker: "tcp://127.0.0.1:1", ClientID: "retrying"})
	require.NoError(t, err)
	defer func() { _ = client.Disconnect(context.Background()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_ = client.Connect(ctx) // gives up here while paho keeps retrying

	require.True(t, client.client.IsConnected(), "paho counts a pending retry as connected")
	assert.False(t, client.IsConnected(), "nothing can be subscribed until the connection is up")
}

func TestNewPahoFailsWithInvalidTLSCAFile(t *testing.T) {
	client, err := NewPaho(Config{
		Enabled:   true,
		Broker:    "tls://127.0.0.1:8883",
		TLSCAFile: "/does/not/exist.pem",
	})
	assert.Nil(t, client)
	assert.Error(t, err)
}

func TestNewPahoReconnectOptions(t *testing.T) {
	client, err := NewPaho(Config{Broker: "tcp://example.com:1883"})
	require.NoError(t, err)
	require.NotNil(t, client)

	opts := client.client.OptionsReader()
	assert.True(t, opts.AutoReconnect())
	assert.True(t, opts.ConnectRetry())
	assert.Equal(t, reconnectMaxDelay, opts.MaxReconnectInterval())
}

func TestNewPahoValidationAndDefaults(t *testing.T) {
	t.Run("empty broker", func(t *testing.T) {
		client, err := NewPaho(Config{})
		assert.Nil(t, client)
		assert.EqualError(t, err, "mqtt broker required when enabled")
	})

	t.Run("parse error", func(t *testing.T) {
		client, err := NewPaho(Config{Broker: "tcp://example.com/%zz"})
		assert.Nil(t, client)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "parse mqtt broker")
	})

	t.Run("unsupported scheme", func(t *testing.T) {
		client, err := NewPaho(Config{Broker: "udp://example.com:1883"})
		assert.Nil(t, client)
		assert.EqualError(t, err, "unsupported mqtt broker scheme \"udp\"")
	})

	t.Run("default client id from hostname", func(t *testing.T) {
		withHostnameStub(t, func() (string, error) { return "test-host", nil })
		client, err := NewPaho(Config{Broker: "tcp://example.com:1883"})
		require.NoError(t, err)
		assert.Equal(t, "sbam-test-host", client.cfg.ClientID)
	})

	t.Run("tls scheme builds config", func(t *testing.T) {
		certPEM, keyPEM := generateTestCertificate(t)
		caFile := writeTempFile(t, certPEM)
		certFile := writeTempFile(t, certPEM)
		keyFile := writeTempFile(t, keyPEM)

		withSystemCertPoolStub(t, func() (*x509.CertPool, error) { return nil, nil })

		client, err := NewPaho(Config{
			Broker:           "tls://example.com:8883",
			TLSCAFile:        caFile,
			TLSClientCert:    certFile,
			TLSClientCertKey: keyFile,
		})
		require.NoError(t, err)
		assert.NotNil(t, client)
	})
}

func TestPahoMethodsWithFakeClient(t *testing.T) {
	t.Run("connect closed client", func(t *testing.T) {
		client := newFakePahoClient()
		wrapper := &Paho{client: client}
		wrapper.closed.Store(true)

		err := wrapper.Connect(context.Background())
		assert.EqualError(t, err, "mqtt client closed")
	})

	t.Run("connect already connected", func(t *testing.T) {
		client := newFakePahoClient()
		client.setConnected(true)
		wrapper := &Paho{client: client}

		assert.NoError(t, wrapper.Connect(context.Background()))
	})

	t.Run("connect delegates token", func(t *testing.T) {
		client := newFakePahoClient()
		client.connectToken = newCompleteToken(nil)
		wrapper := &Paho{client: client}

		assert.NoError(t, wrapper.Connect(context.Background()))
	})

	t.Run("disconnect nil context and second call", func(t *testing.T) {
		client := newFakePahoClient()
		wrapper := &Paho{client: client}

		assert.NoError(t, wrapper.Disconnect(testNilContext()))
		assert.NoError(t, wrapper.Disconnect(context.Background()))
		disconnectCalls := client.disconnectCallsSnapshot()
		assert.Len(t, disconnectCalls, 1)
		assert.Equal(t, uint(disconnectQuiesceMS), disconnectCalls[0])
	})

	t.Run("disconnect context canceled", func(t *testing.T) {
		client := newFakePahoClient()
		client.disconnectDelay = 50 * time.Millisecond
		wrapper := &Paho{client: client}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := wrapper.Disconnect(ctx)
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("publish blank topic", func(t *testing.T) {
		wrapper := &Paho{client: newFakePahoClient()}
		assert.EqualError(t, wrapper.Publish(context.Background(), "   ", 1, false, nil), "mqtt topic required")
	})

	t.Run("publish delegates token", func(t *testing.T) {
		client := newFakePahoClient()
		client.publishToken = newCompleteToken(nil)
		wrapper := &Paho{client: client}

		assert.NoError(t, wrapper.Publish(context.Background(), "topic", 1, true, []byte("payload")))
		publishCalls := client.publishCallsSnapshot()
		require.Len(t, publishCalls, 1)
		assert.Equal(t, "topic", publishCalls[0].topic)
	})

	t.Run("subscribe validation", func(t *testing.T) {
		wrapper := &Paho{client: newFakePahoClient()}
		assert.EqualError(t, wrapper.Subscribe(context.Background(), " ", 1, func(string, []byte) {}), "mqtt topic required")
		assert.EqualError(t, wrapper.Subscribe(context.Background(), "topic", 1, nil), "mqtt handler required")
	})

	t.Run("subscribe callback copies payload", func(t *testing.T) {
		client := newFakePahoClient()
		client.subscribeToken = newCompleteToken(nil)
		wrapper := &Paho{client: client}

		var gotTopic string
		var gotPayload []byte
		err := wrapper.Subscribe(context.Background(), "topic", 1, func(topic string, payload []byte) {
			gotTopic = topic
			gotPayload = payload
		})
		require.NoError(t, err)

		payload := []byte("hello")
		client.subscribeHandlerFunc()(client, fakeMessage{topic: "topic", payload: payload})
		payload[0] = 'x'

		assert.Equal(t, "topic", gotTopic)
		assert.Equal(t, []byte("hello"), gotPayload)
	})
}

func TestWaitTokenBranches(t *testing.T) {
	t.Run("nil context success", func(t *testing.T) {
		assert.NoError(t, waitToken(testNilContext(), newCompleteToken(nil)))
	})

	t.Run("deadline already exceeded", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		assert.ErrorIs(t, waitToken(ctx, newPendingToken(nil)), context.DeadlineExceeded)
	})

	t.Run("timeout returns paho timed out sentinel", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
		defer cancel()
		err := waitToken(ctx, newPendingToken(errors.New("token timeout")))
		assert.Error(t, err)
		assert.True(t, errors.Is(err, context.DeadlineExceeded) || errors.Is(err, paho.TimedOut))
	})

	t.Run("timeout returns context error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := waitToken(ctx, newPendingToken(nil))
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("timeout with no context error returns paho timed out", func(t *testing.T) {
		ctx := &steadyDeadlineContext{deadline: time.Now().Add(2 * time.Millisecond)}
		err := waitToken(ctx, newPendingToken(nil))
		assert.ErrorIs(t, err, paho.TimedOut)
	})

	t.Run("expired deadline timeout branch returns context error", func(t *testing.T) {
		ctx := &errAfterTimeoutContext{deadline: time.Now().Add(1 * time.Millisecond)}
		err := waitToken(ctx, newPendingToken(nil))
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("timeout returns deadline exceeded after wait", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
		defer cancel()
		err := waitToken(ctx, &fakeToken{
			waitTimeoutFunc: func(timeout time.Duration) bool {
				time.Sleep(10 * time.Millisecond)
				return false
			},
			done: make(chan struct{}),
		})
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("timeout returns context error in deadline branch", func(t *testing.T) {
		ctx := &toggleErrContext{deadline: time.Now().Add(1 * time.Millisecond)}
		err := waitToken(ctx, &fakeToken{
			waitTimeoutFunc: func(timeout time.Duration) bool {
				time.Sleep(5 * time.Millisecond)
				return false
			},
			done: make(chan struct{}),
		})
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("completed token returns token error", func(t *testing.T) {
		tokenErr := errors.New("publish failed")
		assert.Equal(t, tokenErr, waitToken(context.Background(), newCompleteToken(tokenErr)))
	})
}

func TestBuildTLSConfigBranches(t *testing.T) {
	t.Run("insecure skip", func(t *testing.T) {
		cfg, err := buildTLSConfig(Config{Broker: "tls://broker", TLSInsecureSkip: true})
		require.NoError(t, err)
		assert.True(t, cfg.InsecureSkipVerify)
	})

	t.Run("mismatched client cert and key", func(t *testing.T) {
		cfg, err := buildTLSConfig(Config{TLSClientCert: "cert.pem"})
		assert.Nil(t, cfg)
		assert.EqualError(t, err, "mqtt TLS client certificate and key must both be set")
	})

	t.Run("read CA file error", func(t *testing.T) {
		withSystemCertPoolStub(t, func() (*x509.CertPool, error) { return nil, nil })
		withReadFileStub(t, func(string) ([]byte, error) { return nil, errors.New("boom") })

		cfg, err := buildTLSConfig(Config{TLSCAFile: "ca.pem"})
		assert.Nil(t, cfg)
		assert.EqualError(t, err, "read mqtt CA file: boom")
	})

	t.Run("append CA certificates error", func(t *testing.T) {
		withSystemCertPoolStub(t, func() (*x509.CertPool, error) { return nil, nil })
		withReadFileStub(t, func(string) ([]byte, error) { return []byte("not a cert"), nil })

		cfg, err := buildTLSConfig(Config{TLSCAFile: "ca.pem"})
		assert.Nil(t, cfg)
		assert.EqualError(t, err, "append mqtt CA certificates: no certificates added")
	})

	t.Run("client certificate load error", func(t *testing.T) {
		withLoadX509KeyPairStub(t, func(string, string) (tls.Certificate, error) {
			return tls.Certificate{}, errors.New("bad pair")
		})

		cfg, err := buildTLSConfig(Config{TLSClientCert: "cert.pem", TLSClientCertKey: "key.pem"})
		assert.Nil(t, cfg)
		assert.EqualError(t, err, "load mqtt client certificate: bad pair")
	})

	t.Run("successful CA and client certificate load", func(t *testing.T) {
		certPEM, keyPEM := generateTestCertificate(t)
		caFile := writeTempFile(t, certPEM)
		certFile := writeTempFile(t, certPEM)
		keyFile := writeTempFile(t, keyPEM)

		withSystemCertPoolStub(t, func() (*x509.CertPool, error) { return nil, nil })

		cfg, err := buildTLSConfig(Config{
			Broker:           "tls://broker",
			TLSCAFile:        caFile,
			TLSClientCert:    certFile,
			TLSClientCertKey: keyFile,
		})
		require.NoError(t, err)
		require.NotNil(t, cfg)
		assert.NotNil(t, cfg.RootCAs)
		assert.Len(t, cfg.Certificates, 1)
	})
}

func TestDefaultClientIDFallbacks(t *testing.T) {
	withHostnameStub(t, func() (string, error) { return "", errors.New("hostname failed") })
	assert.Equal(t, defaultTopicPrefix, defaultClientID())

	withHostnameStub(t, func() (string, error) { return "   ", nil })
	assert.Equal(t, defaultTopicPrefix, defaultClientID())
}

func TestPublisherErrorBranches(t *testing.T) {
	t.Run("publish error helper uses expected topic", func(t *testing.T) {
		client := &fakeMQTTClient{}
		PublishError(context.Background(), client, " /prefix/ ", ErrorPayload{Error: "failed"})
		require.Len(t, client.publishes, 1)
		assert.Equal(t, "prefix/error", client.publishes[0].topic)
		assert.False(t, client.publishes[0].retained)
		var payload ErrorPayload
		require.NoError(t, json.Unmarshal(client.publishes[0].payload, &payload))
		assert.False(t, payload.Timestamp.IsZero())
	})

	t.Run("availability nil client", func(t *testing.T) {
		PublishAvailability(context.Background(), nil, "", false)
	})

	t.Run("availability publish error", func(t *testing.T) {
		client := &fakeMQTTClient{publishErr: errors.New("publish failed")}
		PublishAvailability(context.Background(), client, "prefix", false)
	})

	t.Run("publish json nil client", func(t *testing.T) {
		publishJSON(context.Background(), nil, "topic", 1, false, map[string]string{"ok": "yes"})
	})

	t.Run("publish json marshal error", func(t *testing.T) {
		client := &fakeMQTTClient{}
		publishJSON(context.Background(), client, "topic", 1, false, map[string]float64{"bad": math.NaN()})
		assert.Empty(t, client.publishes)
	})

	t.Run("publish json publish error", func(t *testing.T) {
		client := &fakeMQTTClient{publishErr: errors.New("publish failed")}
		publishJSON(context.Background(), client, "topic", 1, false, map[string]string{"ok": "yes"})
		require.Len(t, client.publishes, 1)
	})
}

func TestPublisherSwallowsErrorsAndLogsWarn(t *testing.T) {
	observed := withObservedLogger(t)
	client := &fakeMQTTClient{publishErr: errors.New("publish failed")}

	assert.NotPanics(t, func() {
		PublishState(context.Background(), client, "", StatePayload{})
	})
	assert.NotPanics(t, func() {
		PublishError(context.Background(), client, "", ErrorPayload{Error: "failed"})
	})
	assert.NotPanics(t, func() {
		PublishAvailability(context.Background(), client, "", false)
	})

	warnCount := 0
	for _, entry := range observed.AllUntimed() {
		if entry.Level == zap.WarnLevel {
			warnCount++
		}
	}
	assert.Equal(t, 3, warnCount)
	assert.Equal(t, 3, observed.FilterMessage("mqtt publish failed").Len())
}

// delayConnectHandler holds paho's connect handler back at its first log line
// until paho's resume step is over. paho v1.5.1 runs both at once, and resume
// re-sends a publish the handler has just stored while it is still being
// written (a data race inside the library).
func delayConnectHandler(t *testing.T) {
	t.Helper()
	var core zapcore.Core = delayedCore{Core: *testLogCore.Load(), message: "mqtt connection established"}
	previous := testLogCore.Swap(&core)
	t.Cleanup(func() { testLogCore.Store(previous) })
}

type delayedCore struct {
	zapcore.Core
	message string
}

func (c delayedCore) Write(entry zapcore.Entry, fields []zapcore.Field) error {
	if entry.Message == c.message {
		time.Sleep(200 * time.Millisecond)
	}
	return c.Core.Write(entry, fields)
}

func newTestBroker(t *testing.T, address string, ledger *brokerauth.Ledger) *testBroker {
	t.Helper()

	server := broker.New(nil)
	server.Options.Capabilities.Compatibilities.ObscureNotAuthorized = true
	server.Options.Capabilities.Compatibilities.PassiveClientDisconnect = true
	server.Options.Capabilities.Compatibilities.NoInheritedPropertiesOnAck = true

	var err error
	if ledger == nil {
		err = server.AddHook(new(brokerauth.AllowHook), nil)
	} else {
		err = server.AddHook(new(brokerauth.Hook), &brokerauth.Options{Ledger: ledger})
	}
	require.NoError(t, err)

	listener := listeners.NewTCP(listeners.Config{ID: "mqtt-test", Address: address})
	require.NoError(t, server.AddListener(listener))

	go func() {
		_ = server.Serve()
	}()

	assert.Eventually(t, func() bool {
		conn, err := net.DialTimeout("tcp", address, 100*time.Millisecond)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	}, testTimeout, 50*time.Millisecond)

	return &testBroker{server: server, address: address}
}

// Close shuts the broker down. mochi's Server.Close disconnects the clients
// registered when it runs and then waits for every connection to end, so a
// client that reconnects in between (paho auto-reconnect) would make it wait
// forever. Late connections are therefore stopped until it returns.
func (b *testBroker) Close() {
	if b == nil || b.server == nil {
		return
	}
	server := b.server
	b.server = nil

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Close()
	}()

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			stopBrokerClients(server)
		}
	}
}

func stopBrokerClients(server *broker.Server) {
	for _, client := range server.Clients.GetAll() {
		client.Stop(errors.New("test broker stopping"))
	}
}

func (b *testBroker) Crash() {
	if b == nil || b.server == nil {
		return
	}

	stopBrokerClients(b.server)
	b.Close()
}

func reserveTCPAddress(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()

	return listener.Addr().String()
}

func mustConnectClient(t *testing.T, cfg Config) Client {
	t.Helper()

	client, err := New(cfg)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	require.NoError(t, client.Connect(ctx))

	return client
}

func disconnectClient(t *testing.T, client Client) {
	t.Helper()
	if client == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	assert.NoError(t, client.Disconnect(ctx))
}

func waitForMessage(t *testing.T, messages <-chan receivedMessage) receivedMessage {
	t.Helper()

	select {
	case message := <-messages:
		return message
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for MQTT message")
		return receivedMessage{}
	}
}

type fakeToken struct {
	waitTimeoutFunc func(time.Duration) bool
	done            chan struct{}
	err             error
}

func newCompleteToken(err error) *fakeToken {
	done := make(chan struct{})
	close(done)
	return &fakeToken{
		waitTimeoutFunc: func(time.Duration) bool { return true },
		done:            done,
		err:             err,
	}
}

func newPendingToken(err error) *fakeToken {
	return &fakeToken{
		waitTimeoutFunc: func(time.Duration) bool { return false },
		done:            make(chan struct{}),
		err:             err,
	}
}

func (t *fakeToken) Wait() bool {
	<-t.done
	return true
}

func (t *fakeToken) WaitTimeout(timeout time.Duration) bool {
	return t.waitTimeoutFunc(timeout)
}

func (t *fakeToken) Done() <-chan struct{} {
	return t.done
}

func (t *fakeToken) Error() error {
	return t.err
}

type publishCall struct {
	topic    string
	qos      byte
	retained bool
	payload  []byte
}

type fakePahoClient struct {
	mu               sync.Mutex
	connected        bool
	connectToken     paho.Token
	publishToken     paho.Token
	subscribeToken   paho.Token
	connectCalls     int
	subscribeHandler paho.MessageHandler
	publishCalls     []publishCall
	disconnectCalls  []uint
	disconnectDelay  time.Duration
}

func newFakePahoClient() *fakePahoClient {
	return &fakePahoClient{
		connectToken:   newCompleteToken(nil),
		publishToken:   newCompleteToken(nil),
		subscribeToken: newCompleteToken(nil),
	}
}

func (c *fakePahoClient) IsConnected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected
}

func (c *fakePahoClient) IsConnectionOpen() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected
}

func (c *fakePahoClient) Connect() paho.Token {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.connectCalls++
	c.connected = true
	return c.connectToken
}

func (c *fakePahoClient) Disconnect(quiesce uint) {
	c.mu.Lock()
	c.disconnectCalls = append(c.disconnectCalls, quiesce)
	disconnectDelay := c.disconnectDelay
	c.mu.Unlock()
	if disconnectDelay > 0 {
		time.Sleep(disconnectDelay)
	}
	c.mu.Lock()
	c.connected = false
	c.mu.Unlock()
}

func (c *fakePahoClient) Publish(topic string, qos byte, retained bool, payload interface{}) paho.Token {
	var body []byte
	switch value := payload.(type) {
	case []byte:
		body = append([]byte(nil), value...)
	case string:
		body = []byte(value)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.publishCalls = append(c.publishCalls, publishCall{topic: topic, qos: qos, retained: retained, payload: body})
	return c.publishToken
}

func (c *fakePahoClient) Subscribe(topic string, qos byte, callback paho.MessageHandler) paho.Token {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.subscribeHandler = callback
	return c.subscribeToken
}

func (c *fakePahoClient) SubscribeMultiple(filters map[string]byte, callback paho.MessageHandler) paho.Token {
	return newCompleteToken(nil)
}

func (c *fakePahoClient) Unsubscribe(topics ...string) paho.Token {
	return newCompleteToken(nil)
}

func (c *fakePahoClient) AddRoute(topic string, callback paho.MessageHandler) {}

func (c *fakePahoClient) OptionsReader() paho.ClientOptionsReader { return paho.ClientOptionsReader{} }

func (c *fakePahoClient) setConnected(connected bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.connected = connected
}

func (c *fakePahoClient) connectCallsCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connectCalls
}

func (c *fakePahoClient) disconnectCallsSnapshot() []uint {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]uint(nil), c.disconnectCalls...)
}

func (c *fakePahoClient) publishCallsSnapshot() []publishCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]publishCall(nil), c.publishCalls...)
}

func (c *fakePahoClient) subscribeHandlerFunc() paho.MessageHandler {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.subscribeHandler
}

type fakeMessage struct {
	topic   string
	payload []byte
}

func (m fakeMessage) Duplicate() bool   { return false }
func (m fakeMessage) Qos() byte         { return 1 }
func (m fakeMessage) Retained() bool    { return false }
func (m fakeMessage) Topic() string     { return m.topic }
func (m fakeMessage) MessageID() uint16 { return 1 }
func (m fakeMessage) Payload() []byte   { return m.payload }
func (m fakeMessage) Ack()              {}

func testNilContext() context.Context {
	return nil
}

type fakeMQTTClient struct {
	publishErr error
	publishes  []publishCall
}

func (c *fakeMQTTClient) Connect(ctx context.Context) error { return nil }

func (c *fakeMQTTClient) Disconnect(ctx context.Context) error { return nil }

func (c *fakeMQTTClient) Publish(ctx context.Context, topic string, qos byte, retained bool, payload []byte) error {
	c.publishes = append(c.publishes, publishCall{topic: topic, qos: qos, retained: retained, payload: append([]byte(nil), payload...)})
	return c.publishErr
}

func (c *fakeMQTTClient) Subscribe(ctx context.Context, topic string, qos byte, handler MessageHandler) error {
	return nil
}

func (c *fakeMQTTClient) IsConnected() bool { return true }

func (c *fakeMQTTClient) OnConnect(cb func()) {}

func withObservedLogger(t *testing.T) *observer.ObservedLogs {
	t.Helper()

	core, observed := observer.New(zap.DebugLevel)
	previous := testLogCore.Swap(&core)
	t.Cleanup(func() { testLogCore.Store(previous) })

	return observed
}

func withHostnameStub(t *testing.T, stub func() (string, error)) {
	t.Helper()
	previous := hostnameFunc
	hostnameFunc = stub
	t.Cleanup(func() {
		hostnameFunc = previous
	})
}

func withSystemCertPoolStub(t *testing.T, stub func() (*x509.CertPool, error)) {
	t.Helper()
	previous := systemCertPoolFunc
	systemCertPoolFunc = stub
	t.Cleanup(func() {
		systemCertPoolFunc = previous
	})
}

func withReadFileStub(t *testing.T, stub func(string) ([]byte, error)) {
	t.Helper()
	previous := readFileFunc
	readFileFunc = stub
	t.Cleanup(func() {
		readFileFunc = previous
	})
}

func withLoadX509KeyPairStub(t *testing.T, stub func(string, string) (tls.Certificate, error)) {
	t.Helper()
	previous := loadX509KeyPairFunc
	loadX509KeyPairFunc = stub
	t.Cleanup(func() {
		loadX509KeyPairFunc = previous
	})
}

func writeTempFile(t *testing.T, content []byte) string {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "mqtt-*")
	require.NoError(t, err)
	_, err = file.Write(content)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	return file.Name()
}

func generateTestCertificate(t *testing.T) ([]byte, []byte) {
	t.Helper()
	privateKey, err := rsa.GenerateKey(crand.Reader, 2048)
	require.NoError(t, err)

	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "mqtt-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{
			x509.ExtKeyUsageClientAuth,
			x509.ExtKeyUsageServerAuth,
		},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}

	derBytes, err := x509.CreateCertificate(crand.Reader, template, template, &privateKey.PublicKey, privateKey)
	require.NoError(t, err)

	certPEM := pemEncodeCertificate(derBytes)
	keyPEM := pemEncodePrivateKey(privateKey)
	return certPEM, keyPEM
}

func pemEncodeCertificate(der []byte) []byte {
	return pemEncode("CERTIFICATE", der)
}

func pemEncodePrivateKey(key *rsa.PrivateKey) []byte {
	return pemEncode("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key))
}

func pemEncode(blockType string, bytes []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: bytes})
}

type toggleErrContext struct {
	deadline time.Time
	errCalls int
}

func (c *toggleErrContext) Deadline() (time.Time, bool) {
	return c.deadline, true
}

func (c *toggleErrContext) Done() <-chan struct{} {
	return nil
}

func (c *toggleErrContext) Err() error {
	c.errCalls++
	if c.errCalls == 1 {
		return nil
	}
	return context.DeadlineExceeded
}

func (c *toggleErrContext) Value(key any) any {
	return nil
}

type steadyDeadlineContext struct {
	deadline time.Time
}

func (c *steadyDeadlineContext) Deadline() (time.Time, bool) {
	return c.deadline, true
}

func (c *steadyDeadlineContext) Done() <-chan struct{} {
	return nil
}

func (c *steadyDeadlineContext) Err() error {
	return nil
}

func (c *steadyDeadlineContext) Value(key any) any {
	return nil
}

type errAfterTimeoutContext struct {
	deadline time.Time
	mu       sync.Mutex
	calls    int
}

func (c *errAfterTimeoutContext) Deadline() (time.Time, bool) {
	return c.deadline, true
}

func (c *errAfterTimeoutContext) Done() <-chan struct{} {
	return nil
}

func (c *errAfterTimeoutContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.calls++
	if c.calls == 1 {
		time.Sleep(2 * time.Millisecond)
		return nil
	}
	return context.DeadlineExceeded
}

func (c *errAfterTimeoutContext) Value(key any) any {
	return nil
}

func TestSanitizeBrokerParseError(t *testing.T) {
	// An invalid URL that url.Parse rejects returns the raw input.
	raw := ":// invalid : //"
	assert.Equal(t, raw, sanitizeBroker(raw))
}

func TestSanitizeBrokerRemovesUserinfo(t *testing.T) {
	assert.Equal(t, "tcp://example.com:1883", sanitizeBroker("tcp://user:pass@example.com:1883"))
}

func TestPublishAvailabilityNilClient(t *testing.T) {
	// Should not panic with nil client; logs a warning instead.
	assert.NotPanics(t, func() {
		PublishAvailability(context.Background(), nil, "sbam", true)
	})
}

func TestPublishStateNilClient(t *testing.T) {
	assert.NotPanics(t, func() {
		PublishState(context.Background(), nil, "sbam", StatePayload{})
	})
}

func TestPublishErrorNilClient(t *testing.T) {
	assert.NotPanics(t, func() {
		PublishError(context.Background(), nil, "sbam", ErrorPayload{Error: "boom"})
	})
}

func strp(v string) *string { return &v }

func intp(v int) *int { return &v }

// legacyStatePayloads returns state payloads without optimizer fields; their
// JSON is pinned in state_legacy.golden.json (T-0110 regression guard).
func legacyStatePayloads() map[string]StatePayload {
	ts := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	next := ts.Add(time.Hour)
	return map[string]StatePayload{
		"minimal": {LastDecision: "charge", Timestamp: ts},
		"full": {
			BatterySOCPct: f64(52), BatteryCapacityWh: f64(10000), ForecastTodayWh: f64(5100), PwNetWh: f64(-200),
			ChargePct: i16(40), LastDecision: "charge", LastDecisionReason: "forecast_shortfall",
			ForecastHorizon: "default", ConsumptionHorizon: "full_day", ActiveWindow: strp("night"),
			ActiveWindowMaxCharge: f64(3000), ActiveWindowForecastHorizon: strp("next_day"),
			ChargeWindowActive: b(true), ReserveWindowActive: b(false), SchedulerMode: strp("cron"),
			DeprecationWarning: strp("x"), Paused: true, NextRun: &next, Timestamp: ts,
			// #208 reserve and grid import telemetry.
			ReserveTargetWh: f64(2400), ReserveDeficitWh: f64(600), ReserveAtRisk: b(true), GridChargeAllowanceW: f64(1800),
		},
	}
}

// T-0110: legacy state payloads serialize to the golden JSON, with no optimizer fields.
func TestStatePayloadLegacyGolden(t *testing.T) {
	got := map[string]string{}
	for name, payload := range legacyStatePayloads() {
		body, err := json.Marshal(payload)
		require.NoError(t, err)
		got[name] = string(body)
	}
	assertGolden(t, "state_legacy.golden.json", got)
}

func optimizerLiveState() StatePayload {
	return StatePayload{
		BatterySOCPct:      f64(52),
		BatteryCapacityWh:  f64(10000),
		LastDecision:       "charge",
		LastDecisionReason: "optimizer_charge_ahead_of_peak",
		SchedulerMode:      strp("optimize"),
		ChargeWindowActive: b(false),
		OptAction:          strp("charge"),
		OptRateW:           f64(4500),
		OptExpectedCost:    f64(39.40),
		OptHorizonH:        intp(22),
		OptDryRun:          b(false),
		OptReasons:         []string{"optimizer_charge_ahead_of_peak", "optimizer_consumption_static_fallback"},
		Timestamp:          time.Date(2026, 10, 3, 0, 0, 1, 0, time.UTC),
	}
}

// T-0110: an optimizer run result published to the broker carries all opt_*
// fields, and last_decision_reason equals opt_reasons[0].
func TestPublishStateOptimizerFieldsRoundTrip(t *testing.T) {
	address := reserveTCPAddress(t)
	broker := newTestBroker(t, address, nil)
	defer broker.Close()

	subscriber := mustConnectClient(t, Config{Enabled: true, Broker: "tcp://" + address, ClientID: "opt-state-subscriber"})
	defer disconnectClient(t, subscriber)

	messages := make(chan receivedMessage, 1)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	require.NoError(t, subscriber.Subscribe(ctx, stateTopic("sbam"), qosAtLeastOnce, func(topic string, payload []byte) {
		messages <- receivedMessage{topic: topic, payload: payload}
	}))

	publisher := mustConnectClient(t, Config{Enabled: true, Broker: "tcp://" + address, ClientID: "opt-state-publisher"})
	defer disconnectClient(t, publisher)

	PublishState(context.Background(), publisher, "sbam", optimizerLiveState())
	message := waitForMessage(t, messages)

	var raw map[string]any
	require.NoError(t, json.Unmarshal(message.payload, &raw))
	for _, key := range []string{"opt_action", "opt_rate_w", "opt_expected_cost", "opt_horizon_h", "opt_dry_run", "opt_reasons"} {
		assert.Contains(t, raw, key)
	}

	var decoded StatePayload
	require.NoError(t, json.Unmarshal(message.payload, &decoded))
	require.NotNil(t, decoded.OptAction)
	assert.Equal(t, "charge", *decoded.OptAction)
	assert.Equal(t, 4500.0, *decoded.OptRateW)
	assert.Equal(t, 39.40, *decoded.OptExpectedCost)
	assert.Equal(t, 22, *decoded.OptHorizonH)
	assert.False(t, *decoded.OptDryRun)
	require.NotEmpty(t, decoded.OptReasons)
	assert.Equal(t, decoded.LastDecisionReason, decoded.OptReasons[0])
}

// T-0110 edge: on fallback opt_expected_cost is JSON null and zero values
// (rate 0, horizon 0, dry_run false) are still published.
func TestStatePayloadOptimizerFallbackNullCost(t *testing.T) {
	payload := StatePayload{
		LastDecision:       "fallback_defaults",
		LastDecisionReason: "optimizer_fallback_missing_prices",
		SchedulerMode:      strp("optimize"),
		OptAction:          strp("self_consume"),
		OptRateW:           f64(0),
		OptHorizonH:        intp(0),
		OptDryRun:          b(false),
		OptReasons:         []string{"optimizer_fallback_missing_prices"},
		Timestamp:          time.Date(2026, 10, 2, 13, 0, 0, 0, time.UTC),
	}

	body, err := json.Marshal(payload)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"opt_expected_cost":null`)
	assert.Equal(t, 1, strings.Count(string(body), `"opt_expected_cost"`))
	assert.Contains(t, string(body), `"opt_rate_w":0`)
	assert.Contains(t, string(body), `"opt_horizon_h":0`)
	assert.Contains(t, string(body), `"opt_dry_run":false`)

	// Pointer marshalling uses the same rules.
	ptrBody, err := json.Marshal(&payload)
	require.NoError(t, err)
	assert.JSONEq(t, string(body), string(ptrBody))

	var decoded StatePayload
	require.NoError(t, json.Unmarshal(body, &decoded))
	assert.Nil(t, decoded.OptExpectedCost)
	assert.Equal(t, "self_consume", *decoded.OptAction)
}

// T-0110 failure: without OptAction no opt_* key is emitted; a stray cost
// without an action follows plain omitempty rules and is never duplicated.
func TestStatePayloadWithoutOptimizerOmitsFields(t *testing.T) {
	body, err := json.Marshal(StatePayload{LastDecision: "charge"})
	require.NoError(t, err)
	assert.NotContains(t, string(body), "opt_")

	body, err = json.Marshal(StatePayload{LastDecision: "charge", OptExpectedCost: f64(1.5)})
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(body), `"opt_expected_cost":1.5`))
}

func goldenPlan() PlanPayload {
	cet := time.FixedZone("CEST", 2*3600)
	end := time.Date(2026, 10, 4, 0, 0, 0, 0, cet)
	return PlanPayload{
		Timestamp:     time.Date(2026, 10, 2, 12, 0, 1, 0, time.UTC),
		DryRun:        true,
		Currency:      "DKK",
		HorizonH:      3,
		HorizonEnd:    &end,
		StartSocPct:   f64(52.04),
		ExpectedCost:  f64(41.871234),
		TerminalValue: f64(1.93005),
		Reason:        "optimizer_hold_for_later_peak",
		Reasons:       []string{"optimizer_hold_for_later_peak"},
		Hours: []PlanEntry{
			{Start: time.Date(2026, 10, 2, 14, 0, 0, 0, cet), Action: "hold", RateW: 0, SocEndPct: 57.2345, Buy: 1.380049, Sell: 0.62, ConsumptionWh: 610.4, PvWh: 1239.6},
			{Start: time.Date(2026, 10, 2, 15, 0, 0, 0, cet), Action: "hold", RateW: -0.2, SocEndPct: 58.66, Buy: 1.45, Sell: 0.65999, ConsumptionWh: 640, PvWh: 820},
			{Start: time.Date(2026, 10, 2, 16, 0, 0, 0, cet), Action: "discharge", RateW: 1999.6, SocEndPct: 34.55, Buy: 3.62, Sell: 1.98, ConsumptionWh: 980.5, PvWh: 60},
		},
	}
}

// T-0111: PublishPlan sends a retained QoS 1 message to <prefix>/plan whose
// payload (with rounding applied) matches the golden JSON.
func TestPublishPlanGolden(t *testing.T) {
	client := &fakeMQTTClient{}
	PublishPlan(context.Background(), client, "sbam", goldenPlan())

	require.Len(t, client.publishes, 1)
	publish := client.publishes[0]
	assert.Equal(t, "sbam/plan", publish.topic)
	assert.True(t, publish.retained)
	assert.Equal(t, qosAtLeastOnce, publish.qos)

	require.True(t, json.Valid(publish.payload))
	assertGolden(t, "plan.golden.json", json.RawMessage(publish.payload))
}

// T-0111: the plan is retained on the broker, so a late subscriber (e.g. HA
// after a restart) receives it.
func TestPublishPlanRetainedOnBroker(t *testing.T) {
	address := reserveTCPAddress(t)
	broker := newTestBroker(t, address, nil)
	defer broker.Close()

	publisher := mustConnectClient(t, Config{Enabled: true, Broker: "tcp://" + address, ClientID: "plan-publisher"})
	defer disconnectClient(t, publisher)
	PublishPlan(context.Background(), publisher, "site/sbam", goldenPlan())

	subscriber := mustConnectClient(t, Config{Enabled: true, Broker: "tcp://" + address, ClientID: "plan-subscriber"})
	defer disconnectClient(t, subscriber)

	messages := make(chan receivedMessage, 1)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	require.NoError(t, subscriber.Subscribe(ctx, "site/sbam/plan", qosAtLeastOnce, func(topic string, payload []byte) {
		messages <- receivedMessage{topic: topic, payload: payload}
	}))

	message := waitForMessage(t, messages)
	assert.Equal(t, "site/sbam/plan", message.topic)
	var decoded PlanPayload
	require.NoError(t, json.Unmarshal(message.payload, &decoded))
	require.Len(t, decoded.Hours, 3)
	assert.Equal(t, 57.2, decoded.Hours[0].SocEndPct)
}

// T-0111 edge: a fallback plan serializes hours/reasons as [] and the costs
// and SoC as null; ClearPlan sends an empty retained payload.
func TestPublishPlanFallbackAndClear(t *testing.T) {
	client := &fakeMQTTClient{}
	PublishPlan(context.Background(), client, "sbam", PlanPayload{Reason: "optimizer_fallback_missing_prices"})
	require.Len(t, client.publishes, 1)

	body := string(client.publishes[0].payload)
	assert.Contains(t, body, `"hours":[]`)
	assert.Contains(t, body, `"reasons":[]`)
	assert.Contains(t, body, `"expected_cost":null`)
	assert.Contains(t, body, `"terminal_value":null`)
	assert.Contains(t, body, `"start_soc_pct":null`)
	assert.Contains(t, body, `"horizon_end":null`)
	assert.NotContains(t, body, `"ts":"0001-01-01`)

	ClearPlan(context.Background(), client, " /sbam/ ")
	require.Len(t, client.publishes, 2)
	clear := client.publishes[1]
	assert.Equal(t, "sbam/plan", clear.topic)
	assert.Empty(t, clear.payload)
	assert.True(t, clear.retained)
	assert.Equal(t, qosAtLeastOnce, clear.qos)
}

// T-0111 failure: publish errors and nil clients are logged, never fatal, and
// the caller's plan is not mutated by rounding.
func TestPublishPlanErrors(t *testing.T) {
	observed := withObservedLogger(t)
	plan := goldenPlan()

	assert.NotPanics(t, func() { PublishPlan(context.Background(), nil, "sbam", plan) })
	assert.NotPanics(t, func() { ClearPlan(context.Background(), nil, "sbam") })
	PublishPlan(context.Background(), &fakeMQTTClient{publishErr: errors.New("publish failed")}, "sbam", plan)
	ClearPlan(context.Background(), &fakeMQTTClient{publishErr: errors.New("publish failed")}, "sbam")
	assert.Equal(t, 4, observed.FilterMessage("mqtt publish failed").Len())

	assert.Equal(t, 57.2345, plan.Hours[0].SocEndPct)
	assert.Equal(t, 41.871234, *plan.ExpectedCost)
}

func TestRoundTo(t *testing.T) {
	assert.Equal(t, 1.2346, roundTo(1.23456, 4))
	assert.Equal(t, 57.3, roundTo(57.25, 1))
	assert.Equal(t, 1240.0, roundTo(1239.5, 0))
	assert.False(t, math.Signbit(roundTo(-0.2, 0)), "negative zero must be normalized")
	assert.Nil(t, roundPtr(nil, 2))
}

// T-0116 (TC-017a, S-017): the state topic carries no plan or history, and the
// plan carries hourly aggregates only (fixed key sets, retained by design).
func TestOptimizerPayloadsHourlyAggregatesOnly(t *testing.T) {
	stateBody, err := json.Marshal(optimizerLiveState())
	require.NoError(t, err)
	var state map[string]any
	require.NoError(t, json.Unmarshal(stateBody, &state))
	for key := range state {
		assert.NotContains(t, []string{"hours", "plan", "opt_plan", "history", "consumption_profile"}, key)
	}
	for key, value := range state {
		if list, ok := value.([]any); ok {
			assert.Equal(t, "opt_reasons", key, "only reason codes may be a list in state")
			for _, item := range list {
				_, isString := item.(string)
				assert.True(t, isString)
			}
		}
	}

	client := &fakeMQTTClient{}
	PublishPlan(context.Background(), client, "sbam", goldenPlan())
	require.Len(t, client.publishes, 1)
	assert.True(t, client.publishes[0].retained, "plan retention is the documented choice (design §MQTT)")

	var plan map[string]any
	require.NoError(t, json.Unmarshal(client.publishes[0].payload, &plan))
	assert.ElementsMatch(t, []string{"ts", "dry_run", "currency", "horizon_h", "horizon_end", "start_soc_pct", "expected_cost", "terminal_value", "reason", "reasons", "hours"}, mapKeys(plan))

	hours, ok := plan["hours"].([]any)
	require.True(t, ok)
	require.Len(t, hours, 3)
	for _, entry := range hours {
		hour := entry.(map[string]any)
		assert.ElementsMatch(t, []string{"start", "action", "rate_w", "soc_end_pct", "buy", "sell", "consumption_wh", "pv_wh"}, mapKeys(hour))
	}
}

func mapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	return keys
}

// testLogCore receives the package's log entries during tests. TestMain points
// utils.Log at it once: paho goroutines can outlive the test that started them,
// so tests swap this target instead of writing utils.Log.
var testLogCore atomic.Pointer[zapcore.Core]

type swappableCore struct{ fields []zapcore.Field }

func (c swappableCore) Enabled(level zapcore.Level) bool { return (*testLogCore.Load()).Enabled(level) }

func (c swappableCore) With(fields []zapcore.Field) zapcore.Core {
	return swappableCore{fields: append(append([]zapcore.Field{}, c.fields...), fields...)}
}

func (c swappableCore) Check(entry zapcore.Entry, checked *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.Enabled(entry.Level) {
		return checked.AddCore(entry, c)
	}
	return checked
}

func (c swappableCore) Write(entry zapcore.Entry, fields []zapcore.Field) error {
	return (*testLogCore.Load()).Write(entry, append(append([]zapcore.Field{}, c.fields...), fields...))
}

func (c swappableCore) Sync() error { return (*testLogCore.Load()).Sync() }

func installSwappableLogger() {
	core := utils.Log.Desugar().Core()
	testLogCore.Store(&core)
	utils.Log = zap.New(swappableCore{}).Sugar()
}
