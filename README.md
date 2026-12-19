# Pepeunit Go SDK

Go SDK for Pepeunit 1.6.0 and Unit contract version V1. It uses the server-generated `.env` and `io_topics.yml`, HTTPS or HTTP for REST, and MQTT 3.1.1.

## Connect a Unit

1. Register the [Universal Test Unit repository](https://git.pepemoss.com/pepe/pepeunit/units/universal_test_unit) in Pepeunit, then create a Unit from its [V1 manifest](https://git.pepemoss.com/pepe/pepeunit/units/universal_test_unit/-/blob/master/unit.yml).
2. Download that Unit's `.env` from **Management → Unit files** and place it in the checkout root before running the example. Keep the file private.
3. Add this Go module and use [the example](example/main.go).

```sh
go get github.com/w7a8n1y4a/pepeunit_go_client
go run ./example
```

The example reads `input_counter` and publishes integers to `output_counter` using `DELAY_PUB_MSG` from the Unit's current environment. Enable REST and MQTT in `PepeunitClientConfig`. `Connect(ctx)` fetches the current topic map and waits for MQTT and its subscriptions. `Disconnect(ctx)` stops automatic reconnection. Keep `ctx` alive for `RunMainCycle`, which sends the initial and periodic state reports. To use only MQTT, provision `io_topics.yml` beside `.env` or provide `IOTopicsFilePath`.

```go
unit.SetMQTTInputHandler(func(msg pepeunit.MQTTMessage) {
    log.Printf("Input %s: %s", msg.Name, msg.Payload)
})
err := unit.PublishToTopics(ctx, "output_counter", 42)
```

Use output names from the manifest. The SDK publishes strings and byte slices as supplied and JSON-encodes other values. Choose a payload appropriate for the declared codec. The topic map is authoritative for addresses and QoS. When the broker reconnects, the SDK restores subscriptions and refreshes its map. `IOTopicsUpdate` applies a new map at runtime. `EnvUpdate` applies settings at runtime and reconnects if connection parameters change. Use `SetEnvironmentHandler` to apply changes to application settings. `GetSettings().Get` reads custom variables from the current environment, with JSON numbers represented as `json.Number`.

The built-in MQTT transport uses TLS on port 8883. To configure MQTT TLS on another port, supply `MQTTOptions.TLSConfig`. `PU_HTTP_TYPE` configures REST only.

## State, logs, and updates

- `SetStateStorage` and `GetStateStorage` write and read the Unit's REST state string. The concrete REST client provides methods for environment limits, selected firmware and UnitIO queries.
- `GetLogger()` publishes V1 log entries, stores bounded NDJSON next to the application, and responds to `LogSync`. The state reports the version that is currently running.
- `GetSystemState()` includes uptime and Unix time in milliseconds, available and total RAM and storage in bytes, and logical CPU count. Storage describes the filesystem containing the Unit's `.env` file. The SDK reports the highest CPU frequency exposed by the operating system in Hz when available. It keeps IP address, subnet mask, and gateway on the same interface, using the default route when available on Linux, macOS, BSD, and Windows. It omits measurements the operating system does not provide.
- `Update` downloads the selected release asset and its matching environment. The built-in installer supports a native executable or ZIP, TAR, TGZ and TAR.GZ archives. Archives are installed beside `.env`. Use `InstallUpdate` for another installation layout or a platform-specific updater. Built-in downloads and archive extraction are bounded to 512 MiB.
- `Reset` and successful installs request a restart. Supply a `Restart` callback for a supervisor or choose a restart mode. The default uses process replacement on Unix. Use `RestartModeRestartPopen` or a callback on other platforms. `RestartModeNoRestart` stages updates for a separately managed restart.

Go callers provide transport substitutes through the `MQTTClient` and `RESTClient` interfaces. Errors from automatic operations are reported to `SetErrorHandler`.

## References

- [Unit SDK contract and integration checks](https://git.pepemoss.com/pepe/pepeunit/pepeunit/-/blob/master/docs/en/developer/libraries/AGENTS.md)
- [V1 dictionary](https://git.pepemoss.com/pepe/pepeunit/pepeunit_server/-/raw/master/src/interface_adapters/outbound/documents/unit_manifest/v1/dictionary.yml)
- [Example `unit.yml`](https://git.pepemoss.com/pepe/pepeunit/units/universal_test_unit/-/blob/master/unit.yml)
