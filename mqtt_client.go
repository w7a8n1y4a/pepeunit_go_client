package pepeunit

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

const mqttDeadline = 10 * time.Second

type mqttSession struct {
	client mqtt.Client
	life   context.Context
	stop   context.CancelFunc
	lost   chan struct{}
	ready  atomic.Bool
	subs   map[string]byte
}

// PepeunitMQTTClient implements QoS 0 and 1 with Paho.
type PepeunitMQTTClient struct {
	options   MQTTOptions
	operation sync.Mutex
	mu        sync.RWMutex
	session   *mqttSession
	handler   MQTTInputHandler
	recover   func(context.Context) error
	onLost    func(error)
	onError   func(error)
}

func NewPepeunitMQTTClient(options MQTTOptions) *PepeunitMQTTClient {
	if options.TLSConfig != nil {
		options.TLSConfig = options.TLSConfig.Clone()
	}
	return &PepeunitMQTTClient{options: options}
}

func (c *PepeunitMQTTClient) Connect(ctx context.Context, settings *Settings, subscriptions map[string]byte) error {
	if settings.PU_MQTT_HOST == "" {
		return errors.New("PU_MQTT_HOST is required")
	}
	if err := validateSubscriptions(subscriptions); err != nil {
		return err
	}
	if _, err := settings.UnitUUID(); err != nil {
		return err
	}
	c.operation.Lock()
	defer c.operation.Unlock()

	session, err := c.newSession(settings, subscriptions)
	if err != nil {
		return err
	}
	if err := c.open(ctx, session); err != nil {
		session.stop()
		return err
	}
	c.mu.Lock()
	old := c.session
	c.session = session
	c.mu.Unlock()
	c.closeSession(old)
	go c.reconnect(session)
	return nil
}

func (c *PepeunitMQTTClient) newSession(settings *Settings, subscriptions map[string]byte) (*mqttSession, error) {
	life, stop := context.WithCancel(context.Background())
	session := &mqttSession{life: life, stop: stop, lost: make(chan struct{}, 1), subs: cloneMap(subscriptions)}
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		stop()
		return nil, err
	}
	host := net.JoinHostPort(settings.PU_MQTT_HOST, strconv.Itoa(settings.PU_MQTT_PORT))
	opts := mqtt.NewClientOptions().
		SetClientID(fmt.Sprintf("%x", random)).
		SetUsername(settings.PU_AUTH_TOKEN).
		SetPassword("").
		SetCleanSession(true).
		SetAutoReconnect(false).
		SetConnectRetry(false).
		SetConnectTimeout(mqttDeadline).
		SetWriteTimeout(mqttDeadline).
		SetKeepAlive(time.Duration(settings.PU_MQTT_KEEPALIVE) * time.Second).
		SetPingTimeout(time.Duration(settings.PU_MQTT_PING_INTERVAL) * time.Second).
		SetProtocolVersion(4).
		SetOrderMatters(false).
		SetDefaultPublishHandler(func(_ mqtt.Client, msg mqtt.Message) {
			c.deliver(session, msg)
		}).
		SetConnectionLostHandler(func(_ mqtt.Client, err error) {
			session.ready.Store(false)
			select {
			case session.lost <- struct{}{}:
			default:
			}
			if session.life.Err() == nil && c.current() == session && c.onLost != nil {
				c.onLost(fmt.Errorf("MQTT connection lost: %w", err))
			}
		})
	if c.options.TLSConfig != nil || (!c.options.DisableTLS && settings.PU_MQTT_PORT == 8883) {
		tlsConfig := c.options.TLSConfig
		if tlsConfig == nil {
			tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		opts.AddBroker("tls://" + host).SetTLSConfig(tlsConfig.Clone())
	} else {
		opts.AddBroker("tcp://" + host)
	}
	session.client = mqtt.NewClient(opts)
	return session, nil
}

func (c *PepeunitMQTTClient) open(ctx context.Context, session *mqttSession) error {
	ctx, cancel := context.WithTimeout(ctx, mqttDeadline)
	defer cancel()
	token := session.client.Connect()
	if err := waitMQTT(ctx, token); err != nil {
		go func() {
			// A dial can finish after the caller's context has expired.
			<-token.Done()
			if token.Error() == nil {
				session.client.Disconnect(0)
			}
		}()
		return fmt.Errorf("connect MQTT session: %w", err)
	}
	if err := subscribeMQTT(ctx, session.client, session.subs); err != nil {
		session.client.Disconnect(0)
		return err
	}
	if !session.client.IsConnectionOpen() {
		return errors.New("MQTT connection closed before subscriptions were ready")
	}
	session.ready.Store(true)
	return nil
}

func validateSubscriptions(subs map[string]byte) error {
	for topic, qos := range subs {
		if _, err := topicUUID(topic); err != nil || qos > 1 {
			return fmt.Errorf("invalid subscription for %q", topic)
		}
	}
	return nil
}

func subscribeMQTT(ctx context.Context, client mqtt.Client, subs map[string]byte) error {
	if len(subs) == 0 {
		return nil
	}
	token := client.SubscribeMultiple(subs, nil)
	if err := waitMQTT(ctx, token); err != nil {
		return fmt.Errorf("subscribe to MQTT inputs: %w", err)
	}
	ack, valid := token.(*mqtt.SubscribeToken)
	if !valid {
		return errors.New("missing MQTT SUBACK")
	}
	result := ack.Result()
	for topic, qos := range subs {
		if granted, found := result[topic]; !found || granted != qos {
			return fmt.Errorf("broker did not grant QoS %d for %s", qos, topic)
		}
	}
	return nil
}

func waitMQTT(ctx context.Context, token mqtt.Token) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-token.Done():
		return token.Error()
	}
}

func (c *PepeunitMQTTClient) reconnect(session *mqttSession) {
	for {
		select {
		case <-session.life.Done():
			return
		case <-session.lost:
		}
		if session.ready.Load() {
			continue
		}
		c.reopen(session)
	}
}

func (c *PepeunitMQTTClient) reopen(session *mqttSession) {
	backoff := time.Second
	for session.life.Err() == nil {
		timer := time.NewTimer(backoff)
		select {
		case <-session.life.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		var err error
		if c.recover != nil {
			err = c.recover(session.life)
		} else {
			c.operation.Lock()
			if session.life.Err() == nil && !session.ready.Load() {
				err = c.open(session.life, session)
			}
			c.operation.Unlock()
		}
		if err == nil {
			return
		}
		if c.onError != nil {
			c.onError(err)
		}
		if backoff < 15*time.Second {
			backoff *= 2
		}
	}
}

func (c *PepeunitMQTTClient) SetSubscriptions(ctx context.Context, desired map[string]byte) error {
	if err := validateSubscriptions(desired); err != nil {
		return err
	}
	c.operation.Lock()
	defer c.operation.Unlock()
	session := c.current()
	if session == nil || !session.ready.Load() {
		return errors.New("MQTT session is unavailable")
	}
	added := make(map[string]byte)
	removed := make([]string, 0)
	for topic, qos := range desired {
		if old, existed := session.subs[topic]; !existed || old != qos {
			added[topic] = qos
		}
	}
	for topic := range session.subs {
		if _, keep := desired[topic]; !keep {
			removed = append(removed, topic)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, mqttDeadline)
	defer cancel()
	if err := subscribeMQTT(ctx, session.client, added); err != nil {
		c.resetSubscriptions(session)
		return err
	}
	if len(removed) > 0 {
		if err := waitMQTT(ctx, session.client.Unsubscribe(removed...)); err != nil {
			c.resetSubscriptions(session)
			return fmt.Errorf("unsubscribe obsolete MQTT inputs: %w", err)
		}
	}
	session.subs = cloneMap(desired)
	return nil
}

// Restart the clean session with its last committed subscription set after partial failure.
func (c *PepeunitMQTTClient) resetSubscriptions(session *mqttSession) {
	session.ready.Store(false)
	session.client.Disconnect(0)
	select {
	case session.lost <- struct{}{}:
	default:
	}
}

func (c *PepeunitMQTTClient) current() *mqttSession {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.session
}

func (c *PepeunitMQTTClient) PublishMessage(ctx context.Context, topic string, payload []byte, qos byte) error {
	if _, err := topicUUID(topic); err != nil || qos > 1 {
		return errors.New("invalid MQTT destination or QoS")
	}
	session := c.current()
	if session == nil || !session.ready.Load() || !session.client.IsConnectionOpen() {
		return errors.New("MQTT session is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, mqttDeadline)
	defer cancel()
	return waitMQTT(ctx, session.client.Publish(topic, qos, false, payload))
}

func (c *PepeunitMQTTClient) Disconnect(_ context.Context) error {
	c.operation.Lock()
	defer c.operation.Unlock()
	c.mu.Lock()
	session := c.session
	c.session = nil
	c.mu.Unlock()
	c.closeSession(session)
	return nil
}

func (c *PepeunitMQTTClient) closeSession(session *mqttSession) {
	if session != nil {
		session.stop()
		session.ready.Store(false)
		session.client.Disconnect(250)
	}
}

func (c *PepeunitMQTTClient) SetInputHandler(handler MQTTInputHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.handler = handler
}

func (c *PepeunitMQTTClient) deliver(session *mqttSession, msg mqtt.Message) {
	c.mu.RLock()
	handler := c.handler
	active := c.session == session && session.ready.Load()
	c.mu.RUnlock()
	if handler != nil && active {
		handler(MQTTMessage{Topic: msg.Topic(), Payload: append([]byte(nil), msg.Payload()...), QoS: msg.Qos()})
	}
}

func (c *PepeunitMQTTClient) IsConnected() bool {
	session := c.current()
	return session != nil && session.ready.Load() && session.client.IsConnectionOpen()
}
