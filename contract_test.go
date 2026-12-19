package pepeunit

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testUnitID = "01234567-89ab-4cde-8765-0123456789ab"
const testInput = "instance.test/01234567-89ab-4cde-8765-0123456789ac"
const testNewInput = "instance.test/01234567-89ab-4cde-8765-0123456789ad"
const testState = "instance.test/01234567-89ab-4cde-8765-0123456789ae"
const testLog = "instance.test/01234567-89ab-4cde-8765-0123456789af"

func testToken() string {
	payload := `{"type":"Unit","uuid":"` + testUnitID + `"}`
	return "e30." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".signature"
}

func testEnvironment(domain, tag string, port, interval int) string {
	return fmt.Sprintf("PU_DOMAIN=%s\nPU_HTTP_TYPE=http\nPU_MQTT_HOST=127.0.0.1\nPU_MQTT_PORT=%d\nPU_STATE_SEND_INTERVAL=%d\nPU_AUTH_TOKEN=%s\nPU_TAG_VERSION=%s\n", domain, port, interval, testToken(), tag)
}

func testTopics(input string, qos byte) string {
	return fmt.Sprintf("version: 1\ninput:\n  switch:\n    topic: %q\n    qos: %d\noutput:\n  state:\n    topic: %q\n  log:\n    topic: %q\n", input, qos, testState, testLog)
}

func TestV1EnvironmentAndTopicFormats(t *testing.T) {
	env := testEnvironment("instance.test", "v1.6.0", 1883, 60) +
		`ASSIGNMENT=a=b` + "\n" + `STRING="123"` + "\n" + `NULL=null` + "\n" +
		`INT=-9223372036854775808` + "\n" + `SETTINGS='{"label":"it\'s ready","path":"a\\\\b","list":[true,null]}'` + "\n"
	settings, err := parseSettings(".env", []byte(env))
	if err != nil {
		t.Fatal(err)
	}
	value, _ := settings.Get("SETTINGS")
	object := value.(map[string]any)
	if id, _ := settings.UnitUUID(); id != testUnitID || object["label"] != "it's ready" || object["path"] != `a\b` {
		t.Fatalf("unexpected token or typed object: %s %v", id, object)
	}
	if n, _ := settings.Get("INT"); n != json.Number("-9223372036854775808") {
		t.Fatalf("lost integer precision: %v", n)
	}
	if n, _ := settings.GetString("STRING"); n != "123" {
		t.Fatalf("quoted numeric value became %q", n)
	}
	if n, _ := settings.Get("ASSIGNMENT"); n != "a=b" {
		t.Fatalf("value containing '=' became %v", n)
	}
	if n, ok := settings.Get("NULL"); !ok || n != nil {
		t.Fatalf("null literal: %v %v", n, ok)
	}
	if _, err := ParseEnv([]byte(env + "INT=4\n")); err == nil {
		t.Fatal("duplicate variables were accepted")
	}
	ioTopics := testTopics(testInput, 1)
	topics, err := ParseIOTopics([]byte(ioTopics))
	if err != nil {
		t.Fatal(err)
	}
	if topics.Input["switch"].QoS != 1 || topics.Output["state"].QoS != 0 {
		t.Fatalf("incorrect QoS: %+v", topics)
	}
	for _, malformed := range []string{
		strings.Replace(ioTopics, "version: 1", "version: 2", 1),
		strings.Replace(ioTopics, "qos: 1", "qos: 2", 1),
		strings.Replace(ioTopics, testInput, "instance.test/#", 1),
		ioTopics + "---\nversion: 1\n",
	} {
		if _, err := ParseIOTopics([]byte(malformed)); err == nil {
			t.Fatalf("accepted malformed map %q", malformed)
		}
	}
}

func TestV1RESTAndAssetRedirect(t *testing.T) {
	ctx := context.Background()
	final := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Auth-Token") != "" {
			t.Error("asset redirect forwarded Unit credentials to another origin")
		}
		_, _ = io.WriteString(w, "release asset")
	}))
	defer final.Close()

	const base = "/api/v1/units/" + testUnitID
	instance := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == base+"/firmware/asset" {
			if r.Header.Get("Authorization") != "Bearer "+testToken() {
				t.Error("missing Unit credentials on instance asset")
			}
			if r.URL.Query().Get("asset_name") != "release.bin" {
				t.Error("asset query was not preserved")
			}
			http.Redirect(w, r, final.URL+"/release.bin", http.StatusTemporaryRedirect)
			return
		}
		if r.URL.Path == "/unknown" {
			if r.Header.Get("Authorization") != "Bearer "+testToken() {
				t.Error("missing bearer token on failing asset request")
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error_code":42,"detail":"unknown resource"}`)
			return
		}
		if r.Header.Get("X-Auth-Token") != testToken() {
			t.Errorf("missing token on %s", r.URL.Path)
		}
		switch r.URL.Path {
		case base + "/env":
			if r.Header.Get("Accept") != "text/plain" {
				t.Error("dotenv should request text/plain")
			}
			_, _ = io.WriteString(w, "PU_TAG_VERSION=v1.6.0\n")
		case base + "/env/max-size":
			_, _ = io.WriteString(w, `{"max_chars":2048}`)
		case base + "/topics":
			if r.Header.Get("Accept") != "application/yaml" {
				t.Error("topics should request YAML")
			}
			_, _ = io.WriteString(w, testTopics(testInput, 1))
		case base + "/firmware":
			_, _ = io.WriteString(w, `{"uuid":"`+testUnitID+`","tag_name":"v1.6.1"}`)
		case base + "/storage":
			if r.Method == http.MethodPut {
				var data map[string]string
				if err := json.NewDecoder(r.Body).Decode(&data); err != nil || data["state"] != "package state" {
					t.Errorf("invalid storage request: %v %v", data, err)
				}
				w.WriteHeader(http.StatusNoContent)
			} else {
				_, _ = io.WriteString(w, `"package state"`)
			}
		case "/api/v1/unit-io":
			if got := r.URL.Query().Get("output_uuid"); got != strings.Split(testState, "/")[1] {
				t.Errorf("unexpected output UUID %q", got)
			}
			_, _ = io.WriteString(w, `{"count":1,"unit_ios":[]}`)
		case "/api/v1/units":
			if len(r.URL.Query()["unit_io_uuids"]) != 2 {
				t.Errorf("invalid repeated UnitIO query: %v", r.URL.Query())
			}
			_, _ = io.WriteString(w, `{"count":1,"units":[]}`)
		default:
			t.Errorf("unexpected REST path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer instance.Close()

	settings, err := parseSettings(".env", []byte(testEnvironment(strings.TrimPrefix(instance.URL, "http://"), "v1.6.0", 1883, 60)))
	if err != nil {
		t.Fatal(err)
	}
	client := NewPepeunitRESTClient()
	if data, err := client.GetEnvironment(ctx, settings); err != nil || !bytes.Contains(data, []byte("PU_TAG_VERSION")) {
		t.Fatalf("dotenv: %s %v", data, err)
	}
	if maximum, err := client.GetEnvironmentMaxSize(ctx, settings); err != nil || maximum != 2048 {
		t.Fatalf("dotenv size: %d %v", maximum, err)
	}
	if data, err := client.GetIOTopics(ctx, settings); err != nil || !bytes.Contains(data, []byte("version: 1")) {
		t.Fatalf("topics: %s %v", data, err)
	}
	if firmware, err := client.GetFirmware(ctx, settings); err != nil || firmware.TagName != "v1.6.1" {
		t.Fatalf("firmware: %v %v", firmware, err)
	}
	if err := client.SetStateStorage(ctx, settings, "package state"); err != nil {
		t.Fatal(err)
	}
	if state, err := client.GetStateStorage(ctx, settings); err != nil || state != "package state" {
		t.Fatalf("storage: %s %v", state, err)
	}
	if _, err := client.GetInputByOutput(ctx, settings, testState, 10, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetUnitsByIOs(ctx, settings, []string{testUnitID, testUnitID}, 10, 0); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "asset")
	link := instance.URL + base + "/firmware/asset?repository_tag_uuid=" + testUnitID + "&asset_name=release.bin"
	if err := client.DownloadUpdate(ctx, settings, link, path); err != nil {
		t.Fatal(err)
	}
	checkFile(t, path, "release asset")
	var apiErr *APIError
	if err := client.DownloadUpdate(ctx, settings, instance.URL+"/unknown", path); !errors.As(err, &apiErr) || apiErr.StatusCode != 404 || apiErr.ErrorCode != float64(42) {
		t.Fatalf("expected typed HTTP error: %v", err)
	}
	checkFile(t, path, "release asset")
}

type testREST struct {
	env, topics, asset []byte
	downloads          int
	downloadError      error
}

func (r *testREST) GetEnvironment(context.Context, *Settings) ([]byte, error)  { return r.env, nil }
func (r *testREST) GetIOTopics(context.Context, *Settings) ([]byte, error)     { return r.topics, nil }
func (r *testREST) GetStateStorage(context.Context, *Settings) (string, error) { return "", nil }
func (r *testREST) SetStateStorage(context.Context, *Settings, string) error   { return nil }
func (r *testREST) DownloadUpdate(_ context.Context, _ *Settings, _, path string) error {
	r.downloads++
	if r.downloadError != nil {
		return r.downloadError
	}
	return os.WriteFile(path, r.asset, 0600)
}

type testMQTT struct {
	settings        *Settings
	topics          map[string]byte
	handler         MQTTInputHandler
	connects        int
	subscribeError  error
	connectError    error
	lastPublication MQTTMessage
}

func (m *testMQTT) Connect(_ context.Context, settings *Settings, topics map[string]byte) error {
	if m.connectError != nil {
		return m.connectError
	}
	m.settings, m.topics = settings, cloneMap(topics)
	m.connects++
	return nil
}
func (m *testMQTT) Disconnect(context.Context) error { return nil }
func (m *testMQTT) SetSubscriptions(_ context.Context, topics map[string]byte) error {
	if m.subscribeError != nil {
		return m.subscribeError
	}
	m.topics = cloneMap(topics)
	return nil
}
func (m *testMQTT) PublishMessage(_ context.Context, topic string, payload []byte, qos byte) error {
	m.lastPublication = MQTTMessage{Topic: topic, Payload: payload, QoS: qos}
	return nil
}
func (m *testMQTT) SetInputHandler(handler MQTTInputHandler) { m.handler = handler }

func checkFile(t *testing.T, path, expected string) {
	t.Helper()
	if data, err := os.ReadFile(path); err != nil || string(data) != expected {
		t.Fatalf("file %s was not preserved: %q %v", path, data, err)
	}
}

func TestHotEnvironmentAndTopicsPreserveActiveConfigurationOnFailure(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), ".env")
	original := testEnvironment("instance.test", "v1.6.0", 1883, 60)
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	mqtt := &testMQTT{}
	rest := &testREST{topics: []byte(testTopics(testInput, 0))}
	client, err := NewPepeunitClient(PepeunitClientConfig{
		EnvFilePath: path, EnableMQTT: true, EnableREST: true, MQTTClient: mqtt, RESTClient: rest,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(ctx)
	rest.env = []byte(testEnvironment("instance.test", "v1.6.1", 1884, 10))
	mqtt.connectError = errors.New("broker rejected credentials")
	if err := client.RefreshEnvironment(ctx); err == nil {
		t.Fatal("expected session refresh failure")
	}
	checkFile(t, path, original)
	if client.GetSettings().PU_MQTT_PORT != 1883 {
		t.Fatal("failed update changed the active settings")
	}
	mqtt.connectError = nil
	client.SetEnvironmentHandler(func(settings *Settings) {
		if settings.PU_STATE_SEND_INTERVAL != 10 || settings.PU_TAG_VERSION != "v1.6.0" {
			t.Errorf("settings callback reports %v", settings.All())
		}
	})
	if err := client.RefreshEnvironment(ctx); err != nil {
		t.Fatal(err)
	}
	if mqtt.connects != 2 || mqtt.settings.PU_MQTT_PORT != 1884 || client.GetSettings().PU_TAG_VERSION != "v1.6.0" {
		t.Fatalf("MQTT connection or installed tag was not updated correctly")
	}
	checkFile(t, path, string(keepInstalledTag(rest.env, "v1.6.0")))
	rest.env = []byte("PU_MQTT_PORT=-1\n")
	if err := client.RefreshEnvironment(ctx); err == nil || mqtt.connects != 2 {
		t.Fatal("invalid dotenv was accepted")
	}

	rest.topics = []byte(testTopics(testNewInput, 1))
	mqtt.subscribeError = errors.New("broker rejected subscription")
	if err := client.RefreshIOTopics(ctx); err == nil || client.GetIOTopics().Input["switch"].Topic != testInput {
		t.Fatal("rejected topic map was applied")
	}
	mqtt.subscribeError = nil
	if err := client.RefreshIOTopics(ctx); err != nil {
		t.Fatal(err)
	}
	if qos, ok := mqtt.topics[testNewInput]; !ok || qos != 1 || len(mqtt.topics) != 1 {
		t.Fatalf("incorrect active subscriptions %v", mqtt.topics)
	}
	if err := client.PublishState(ctx); err != nil {
		t.Fatal(err)
	}
	if mqtt.lastPublication.Topic != testState || mqtt.lastPublication.QoS != 0 ||
		!bytes.Contains(mqtt.lastPublication.Payload, []byte(`"pu_tag_version":"v1.6.0"`)) {
		t.Fatalf("invalid state publication: %+v", mqtt.lastPublication)
	}
	var state struct {
		Time struct {
			Uptime          *uint64 `json:"uptime"`
			CurrentDatetime uint64  `json:"current_datetime"`
		} `json:"time"`
		CPU struct {
			Cores     uint64  `json:"cores"`
			Frequency *uint64 `json:"frequency"`
		} `json:"cpu"`
		Memory map[string]uint64 `json:"memory"`
	}
	if err := json.Unmarshal(mqtt.lastPublication.Payload, &state); err != nil {
		t.Fatalf("state telemetry is not V1 JSON: %v", err)
	}
	if state.Time.Uptime == nil || state.Time.CurrentDatetime == 0 || state.CPU.Cores == 0 ||
		(state.CPU.Frequency != nil && *state.CPU.Frequency == 0) {
		t.Fatalf("invalid time or processor telemetry: %s", mqtt.lastPublication.Payload)
	}
	if size, ok := state.Memory["flash_size"]; ok && (size == 0 || state.Memory["flash_free"] > size) {
		t.Fatalf("invalid filesystem telemetry: %v", state.Memory)
	}
}

func TestUpdateStagesValidArchiveAndPreservesWorkingFiles(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, ".env")
	executable := filepath.Join(root, "program")
	original := testEnvironment("instance.test", "v1.6.0", 1883, 60)
	for file, content := range map[string]string{path: original, executable: "program v1", filepath.Join(root, "io_topics.yml"): "provisioned"} {
		if err := os.WriteFile(file, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	rest := &testREST{env: []byte(testEnvironment("instance.test", "v1.6.1", 1883, 60)), asset: []byte("damaged zip")}
	client, err := NewPepeunitClient(PepeunitClientConfig{EnvFilePath: path, EnableREST: true, RESTClient: rest, RestartMode: RestartModeNoRestart})
	if err != nil {
		t.Fatal(err)
	}
	command := UpdateCommand{"Update", "v1.6.1", "https://instance.test/release.zip", "release.zip"}
	if err := client.PerformUpdate(ctx, command); err == nil {
		t.Fatal("accepted a damaged archive")
	}
	checkFile(t, path, original)
	checkFile(t, executable, "program v1")
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for name, contents := range map[string]string{"program": "program v2", ".env": "archive environment", "io_topics.yml": "archive topics"} {
		file, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(file, contents); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	rest.asset = archive.Bytes()
	if err := client.PerformUpdate(ctx, command); err != nil {
		t.Fatal(err)
	}
	checkFile(t, executable, "program v2")
	checkFile(t, path, string(rest.env))
	checkFile(t, filepath.Join(root, "io_topics.yml"), "provisioned")
	if client.GetSettings().PU_TAG_VERSION != "v1.6.0" {
		t.Fatal("running process reported a release it has not started")
	}
	if err := client.PerformUpdate(ctx, command); err != nil || rest.downloads != 2 {
		t.Fatalf("duplicate update downloaded asset again: %d %v", rest.downloads, err)
	}
}
