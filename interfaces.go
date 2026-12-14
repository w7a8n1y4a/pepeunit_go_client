package pepeunit

import (
	"context"
	"crypto/tls"
)

type MQTTMessage struct {
	Topic   string
	Name    string
	Payload []byte
	QoS     byte
}

type MQTTInputHandler func(msg MQTTMessage)

// MQTTClient supplies the transport used by the Unit client.
type MQTTClient interface {
	Connect(ctx context.Context, settings *Settings, subscriptions map[string]byte) error
	Disconnect(ctx context.Context) error
	SetSubscriptions(ctx context.Context, subscriptions map[string]byte) error
	PublishMessage(ctx context.Context, topic string, payload []byte, qos byte) error
	SetInputHandler(MQTTInputHandler)
}

// MQTTOptions configures the built-in transport. TLS is independent of REST.
type MQTTOptions struct {
	TLSConfig *tls.Config
	// DisableTLS disables automatic TLS selection on port 8883.
	DisableTLS bool
}

// RESTClient supplies the instance API and asset transport.
type RESTClient interface {
	GetEnvironment(ctx context.Context, settings *Settings) ([]byte, error)
	GetIOTopics(ctx context.Context, settings *Settings) ([]byte, error)
	DownloadUpdate(ctx context.Context, settings *Settings, assetURL, path string) error
	SetStateStorage(ctx context.Context, settings *Settings, state string) error
	GetStateStorage(ctx context.Context, settings *Settings) (string, error)
}
