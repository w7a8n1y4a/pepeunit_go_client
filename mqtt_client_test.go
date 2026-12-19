package pepeunit

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"
)

const newestTestInput = "instance.test/01234567-89ab-4cde-8765-012345678900"
const testMapUpdate = "instance.test/01234567-89ab-4cde-8765-012345678901"

type loopbackREST struct {
	testREST
	document atomic.Value
}

func (r *loopbackREST) GetIOTopics(context.Context, *Settings) ([]byte, error) {
	return []byte(r.document.Load().(string)), nil
}

func loopbackTopics(input string, qos byte) string {
	return testTopics(input, qos) + "    qos: 1\n"
}

type brokerPacket struct {
	peer   *brokerPeer
	packet packets.ControlPacket
}

type brokerPeer struct {
	net.Conn
	out sync.Mutex
}

func (p *brokerPeer) send(packet packets.ControlPacket) error {
	p.out.Lock()
	defer p.out.Unlock()
	return packet.Write(p.Conn)
}

type loopbackBroker struct {
	server  net.Listener
	events  chan brokerPacket
	allowed atomic.Value
	mu      sync.Mutex
	peers   []*brokerPeer
	done    chan struct{}
}

func startLoopbackBroker(t *testing.T) *loopbackBroker {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b := &loopbackBroker{server: listener, events: make(chan brokerPacket, 32), done: make(chan struct{})}
	b.allowed.Store(testInput)
	t.Cleanup(func() {
		close(b.done)
		_ = b.server.Close()
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, p := range b.peers {
			_ = p.Close()
		}
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			peer := &brokerPeer{Conn: conn}
			b.mu.Lock()
			b.peers = append(b.peers, peer)
			b.mu.Unlock()
			go b.serve(peer)
		}
	}()
	return b
}

func (b *loopbackBroker) serve(peer *brokerPeer) {
	defer peer.Close()
	for {
		packet, err := packets.ReadPacket(peer)
		if err != nil {
			return
		}
		select {
		case b.events <- brokerPacket{peer, packet}:
		case <-b.done:
			return
		}
		var response packets.ControlPacket
		switch packet := packet.(type) {
		case *packets.ConnectPacket:
			response = packets.NewControlPacket(packets.Connack)
		case *packets.SubscribePacket:
			ack := packets.NewControlPacket(packets.Suback).(*packets.SubackPacket)
			ack.MessageID = packet.MessageID
			for i, topic := range packet.Topics {
				if topic == b.allowed.Load().(string) || topic == testMapUpdate {
					ack.ReturnCodes = append(ack.ReturnCodes, packet.Qoss[i])
				} else {
					ack.ReturnCodes = append(ack.ReturnCodes, 0x80)
				}
			}
			response = ack
		case *packets.UnsubscribePacket:
			ack := packets.NewControlPacket(packets.Unsuback).(*packets.UnsubackPacket)
			ack.MessageID = packet.MessageID
			response = ack
		case *packets.PublishPacket:
			if packet.Qos == 1 {
				ack := packets.NewControlPacket(packets.Puback).(*packets.PubackPacket)
				ack.MessageID = packet.MessageID
				response = ack
			}
		case *packets.PingreqPacket:
			response = packets.NewControlPacket(packets.Pingresp)
		case *packets.DisconnectPacket:
			return
		}
		if response != nil {
			if err := peer.send(response); err != nil {
				return
			}
		}
	}
}

func packetOf[T packets.ControlPacket](t *testing.T, ctx context.Context, broker *loopbackBroker) (*brokerPeer, T) {
	t.Helper()
	for {
		select {
		case <-ctx.Done():
			var zero T
			t.Fatalf("timed out waiting for MQTT %T: %v", zero, ctx.Err())
			return nil, zero
		case event := <-broker.events:
			if packet, ok := event.packet.(T); ok {
				return event.peer, packet
			}
		}
	}
}

func subscriptionsFrom(packet *packets.SubscribePacket) map[string]byte {
	topics := make(map[string]byte)
	for i, topic := range packet.Topics {
		topics[topic] = packet.Qoss[i]
	}
	return topics
}

func publishFromBroker(peer *brokerPeer, topic, message string) error {
	packet := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	packet.TopicName = topic
	packet.Payload = []byte(message)
	return peer.send(packet)
}

func addControlTopic(value string) string {
	return strings.Replace(value, "output:\n", "  io_topics_update:\n    topic: "+testMapUpdate+"\n    qos: 1\noutput:\n", 1)
}

func TestMQTTQoSHotSubscriptionsAndReconnectWithFreshMap(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	broker := startLoopbackBroker(t)
	port := broker.server.Addr().(*net.TCPAddr).Port

	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte(testEnvironment("instance.test", "v1.6.0", port, 60)), 0600); err != nil {
		t.Fatal(err)
	}
	rest := &loopbackREST{}
	rest.document.Store(addControlTopic(loopbackTopics(testInput, 0)))
	client, err := NewPepeunitClient(PepeunitClientConfig{EnvFilePath: path, EnableMQTT: true, EnableREST: true, RESTClient: rest})
	if err != nil {
		t.Fatal(err)
	}
	messages := make(chan MQTTMessage, 2)
	client.SetMQTTInputHandler(func(msg MQTTMessage) { messages <- msg })
	if err = client.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(context.Background())

	first, auth := packetOf[*packets.ConnectPacket](t, ctx, broker)
	if auth.Username != testToken() || len(auth.Password) != 0 || !auth.CleanSession {
		t.Fatal("MQTT connection did not use the Unit JWT or a clean session")
	}
	_, subscribe := packetOf[*packets.SubscribePacket](t, ctx, broker)
	if got := subscriptionsFrom(subscribe); len(got) != 2 || got[testInput] != 0 || got[testMapUpdate] != 1 {
		t.Fatalf("initial subscriptions: %v", got)
	}
	if err := client.PublishToTopics(ctx, "log", []LogEntry{{Level: "Info", Message: "working"}}); err != nil {
		t.Fatal(err)
	}
	_, publication := packetOf[*packets.PublishPacket](t, ctx, broker)
	if publication.TopicName != testLog || publication.Qos != 1 || publication.Retain {
		t.Fatalf("publication QoS/routing invalid: %#v", publication)
	}

	rest.document.Store(addControlTopic(loopbackTopics(testNewInput, 1)))
	broker.allowed.Store(testNewInput)
	if err := publishFromBroker(first, testMapUpdate, `{"command":"IOTopicsUpdate"}`); err != nil {
		t.Fatal(err)
	}
	diffPeer, subscribe := packetOf[*packets.SubscribePacket](t, ctx, broker)
	if got := subscriptionsFrom(subscribe); diffPeer != first || len(got) != 1 || got[testNewInput] != 1 {
		t.Fatalf("hot subscriptions: %v", got)
	}
	_, unsubscribe := packetOf[*packets.UnsubscribePacket](t, ctx, broker)
	if len(unsubscribe.Topics) != 1 || unsubscribe.Topics[0] != testInput {
		t.Fatalf("removed topics were not unsubscribed: %v", unsubscribe.Topics)
	}

	// The server invalidates the cached address while the broker is unreachable.
	// The very first reconnect must subscribe to the map fetched from REST.
	rest.document.Store(addControlTopic(loopbackTopics(newestTestInput, 1)))
	broker.allowed.Store(newestTestInput)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	for client.mqttClient.(*PepeunitMQTTClient).IsConnected() {
		select {
		case <-ctx.Done():
			t.Fatal("MQTT loss not observed")
		case <-time.After(10 * time.Millisecond):
		}
	}
	client.GetLogger().Info("queued while offline")
	second, subscribe := packetOf[*packets.SubscribePacket](t, ctx, broker)
	if got := subscriptionsFrom(subscribe); second == first || len(got) != 2 || got[newestTestInput] != 1 || got[testMapUpdate] != 1 {
		t.Fatalf("reconnect used stale or incorrect subscriptions: %v", got)
	}
	_, replay := packetOf[*packets.PublishPacket](t, ctx, broker)
	if replay.TopicName != testLog || !strings.Contains(string(replay.Payload), "app: queued while offline") {
		t.Fatalf("offline log not replayed: %s", replay.Payload)
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for client.GetIOTopics().Input["switch"].Topic != newestTestInput {
		select {
		case <-ctx.Done():
			t.Fatal("new session did not become ready")
		case <-ticker.C:
		}
	}
	if err := publishFromBroker(second, newestTestInput, "on"); err != nil {
		t.Fatal(err)
	}
	select {
	case message := <-messages:
		if message.Name != "switch" || string(message.Payload) != "on" {
			t.Fatalf("input dispatch was not restored: %+v", message)
		}
	case <-ctx.Done():
		t.Fatal("publication was not delivered after reconnect")
	}
}
