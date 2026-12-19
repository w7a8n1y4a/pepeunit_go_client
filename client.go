package pepeunit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const maxMQTTPayload = 1024 * 1024

type PepeunitClientConfig struct {
	EnvFilePath        string
	IOTopicsFilePath   string
	LogFilePath        string
	EnableMQTT         bool
	EnableREST         bool
	CycleSpeed         time.Duration
	RestartMode        RestartMode
	FFConsoleLogEnable bool
	MQTTOptions        MQTTOptions
	MQTTClient         MQTTClient
	RESTClient         RESTClient
	InstallUpdate      func(context.Context, UpdateCommand, string) error
	Restart            func(context.Context) error
}

type runtimeConfig struct {
	settings *Settings
	topics   IOTopics
}

type queuedControl struct {
	command UpdateCommand
	session *mqttSession
}

type PepeunitClient struct {
	config     PepeunitClientConfig
	active     atomic.Pointer[runtimeConfig]
	routing    sync.RWMutex
	transition sync.Mutex
	mqttClient MQTTClient
	restClient RESTClient
	logger     *Logger
	startedAt  time.Time

	mu                 sync.RWMutex
	controls           chan queuedControl
	cancelControls     context.CancelFunc
	controlsContext    context.Context
	outputHandler      func(*PepeunitClient)
	inputHandler       MQTTInputHandler
	environmentHandler func(*Settings)
	errorHandler       func(error)
	cancelMain         context.CancelFunc
	pendingTag         string
	resetRequested     bool
	lastState          atomic.Int64
}

func NewPepeunitClient(config PepeunitClientConfig) (*PepeunitClient, error) {
	if config.EnvFilePath == "" {
		config.EnvFilePath = ".env"
	}
	if config.IOTopicsFilePath == "" {
		config.IOTopicsFilePath = filepath.Join(filepath.Dir(config.EnvFilePath), "io_topics.yml")
	}
	if config.LogFilePath == "" {
		config.LogFilePath = filepath.Join(filepath.Dir(config.EnvFilePath), "log.ndjson")
	}
	if config.CycleSpeed == 0 {
		config.CycleSpeed = DefaultCycleSpeed
	}
	if config.CycleSpeed < 0 {
		return nil, errors.New("cycle speed must be positive")
	}
	if config.RestartMode == "" {
		config.RestartMode = DefaultRestartMode
	}
	if config.RestartMode != RestartModeRestartExec && config.RestartMode != RestartModeRestartPopen && config.RestartMode != RestartModeNoRestart {
		return nil, errors.New("invalid restart mode")
	}
	settings, err := LoadSettings(config.EnvFilePath)
	if err != nil {
		return nil, fmt.Errorf("load Unit environment: %w", err)
	}
	if err := checkTransportSettings(settings, config.EnableREST, config.EnableMQTT); err != nil {
		return nil, err
	}
	topics := IOTopics{}
	// With REST enabled the first map is fetched for these credentials. A local
	// map can be provisioned for applications that delegate REST elsewhere.
	if config.EnableMQTT && !config.EnableREST {
		data, err := readConfig(config.IOTopicsFilePath)
		if err != nil {
			return nil, fmt.Errorf("load Unit topics: %w", err)
		}
		topics, err = ParseIOTopics(data)
		if err != nil {
			return nil, err
		}
	}
	c := &PepeunitClient{config: config, startedAt: time.Now()}
	c.active.Store(&runtimeConfig{settings, topics})
	c.logger = newLogger(config.LogFilePath, config.FFConsoleLogEnable, c.currentSettings)
	c.logger.publish = func(ctx context.Context, entries []LogEntry) error {
		return c.PublishToTopics(ctx, "log", entries)
	}
	if config.EnableREST {
		c.restClient = config.RESTClient
		if c.restClient == nil {
			c.restClient = NewPepeunitRESTClient()
		}
	}
	if config.EnableMQTT {
		c.mqttClient = config.MQTTClient
		if c.mqttClient == nil {
			builtin := NewPepeunitMQTTClient(config.MQTTOptions)
			builtin.recover = c.recoverConnection
			builtin.onLost = func(err error) {
				c.reportError("mqtt", "connection lost; retrying", err, false)
			}
			builtin.onError = func(err error) {
				c.logger.record(LogLevelDebug, "mqtt", "reconnect attempt failed", true, false)
				c.notifyError(err)
			}
			c.mqttClient = builtin
		}
		c.mqttClient.SetInputHandler(c.handleInput)
	}
	return c, nil
}

func checkTransportSettings(settings *Settings, rest, mqtt bool) error {
	if rest || mqtt {
		if _, err := settings.UnitUUID(); err != nil {
			return err
		}
		if settings.PU_TAG_VERSION == "" {
			return errors.New("PU_TAG_VERSION is required")
		}
	}
	if rest {
		if _, err := settings.origin(); err != nil {
			return err
		}
	}
	if mqtt && settings.PU_MQTT_HOST == "" {
		return errors.New("PU_MQTT_HOST is required")
	}
	return nil
}

func (c *PepeunitClient) currentSettings() *Settings { return c.active.Load().settings }

func (c *PepeunitClient) Connect(ctx context.Context) error {
	c.transition.Lock()
	defer c.transition.Unlock()
	if c.mqttClient == nil || c.cancelControls != nil {
		return nil
	}
	config := c.active.Load()
	topics := config.topics
	if c.restClient != nil {
		fresh, err := c.fetchTopics(ctx, config.settings)
		if err != nil && topics.Version != 1 {
			return err
		}
		if err == nil {
			topics = fresh
		}
	}
	runContext, cancel := context.WithCancel(context.Background())
	controls := make(chan queuedControl, 32)
	c.mu.Lock()
	c.controls = controls
	c.mu.Unlock()
	c.routing.Lock()
	err := c.mqttClient.Connect(ctx, config.settings.clone(), topics.subscriptions())
	if err == nil {
		c.active.Store(&runtimeConfig{config.settings, topics})
		c.lastState.Store(0)
	}
	c.routing.Unlock()
	if err != nil {
		cancel()
		c.mu.Lock()
		c.controls = nil
		c.mu.Unlock()
		return err
	}
	c.cancelControls = cancel
	c.controlsContext = runContext
	go c.runControls(runContext, controls)
	c.logger.record(LogLevelInfo, "mqtt", "connected", true, false)
	go c.logger.flush(runContext)
	return nil
}

func (c *PepeunitClient) Disconnect(ctx context.Context) error {
	c.StopMainCycle()
	c.transition.Lock()
	defer c.transition.Unlock()
	if c.cancelControls != nil {
		c.cancelControls()
		c.cancelControls = nil
		c.controlsContext = nil
	}
	c.mu.Lock()
	c.controls = nil
	c.mu.Unlock()
	if c.mqttClient != nil {
		return c.mqttClient.Disconnect(ctx)
	}
	return nil
}

func (c *PepeunitClient) fetchTopics(ctx context.Context, settings *Settings) (IOTopics, error) {
	data, err := c.restClient.GetIOTopics(ctx, settings.clone())
	if err != nil {
		return IOTopics{}, fmt.Errorf("download io_topics.yml: %w", err)
	}
	return ParseIOTopics(data)
}

func (c *PepeunitClient) RefreshIOTopics(ctx context.Context) error {
	c.transition.Lock()
	defer c.transition.Unlock()

	if c.restClient == nil {
		return errors.New("REST client is not enabled")
	}
	old := c.active.Load()
	topics, err := c.fetchTopics(ctx, old.settings)
	if err != nil {
		return err
	}
	c.routing.Lock()
	defer c.routing.Unlock()
	if c.cancelControls != nil {
		if err := c.mqttClient.SetSubscriptions(ctx, topics.subscriptions()); err != nil {
			return err
		}
	}
	c.active.Store(&runtimeConfig{old.settings, topics})
	return nil
}

func (c *PepeunitClient) recoverConnection(ctx context.Context) error {
	c.transition.Lock()
	defer c.transition.Unlock()
	if ctx.Err() != nil || c.cancelControls == nil {
		return ctx.Err()
	}
	config := c.active.Load()
	topics := config.topics
	var refreshErr error
	if c.restClient != nil {
		var fresh IOTopics
		fresh, refreshErr = c.fetchTopics(ctx, config.settings)
		if refreshErr == nil {
			topics = fresh
		}
	}
	c.routing.Lock()
	err := c.mqttClient.Connect(ctx, config.settings.clone(), topics.subscriptions())
	if err == nil {
		c.active.Store(&runtimeConfig{config.settings, topics})
	}
	c.routing.Unlock()
	if err != nil {
		return errors.Join(refreshErr, err)
	}
	c.lastState.Store(0)
	c.logger.record(LogLevelInfo, "mqtt", "connection restored", true, false)
	go c.logger.flush(c.controlsContext)
	if refreshErr != nil {
		go func(ctx context.Context) {
			if err := c.refreshTopicsWithRetry(ctx); err != nil && ctx.Err() == nil {
				c.reportError("rest", "topic refresh failed", err, true)
			}
		}(c.controlsContext)
	}
	return nil
}

func (c *PepeunitClient) refreshTopicsWithRetry(ctx context.Context) error {
	for attempt := 0; ; attempt++ {
		err := c.RefreshIOTopics(ctx)
		if err == nil || ctx.Err() != nil {
			return err
		}
		if attempt == 3 {
			return err
		}
		wait := time.NewTimer(time.Duration(1<<attempt) * time.Second)
		select {
		case <-ctx.Done():
			wait.Stop()
			return ctx.Err()
		case <-wait.C:
		}
	}
}

func (c *PepeunitClient) RefreshEnvironment(ctx context.Context) error {
	settings, err := c.refreshEnvironment(ctx)
	if err != nil {
		return err
	}
	c.mu.RLock()
	handler := c.environmentHandler
	c.mu.RUnlock()
	if handler != nil {
		handler(settings.clone())
	}
	return nil
}

func (c *PepeunitClient) refreshEnvironment(ctx context.Context) (*Settings, error) {
	c.transition.Lock()
	defer c.transition.Unlock()
	if c.restClient == nil {
		return nil, errors.New("REST client is not enabled")
	}
	old := c.active.Load()
	data, err := c.restClient.GetEnvironment(ctx, old.settings.clone())
	if err != nil {
		return nil, err
	}
	if _, err := parseSettings(c.config.EnvFilePath, data); err != nil {
		return nil, err
	}
	tag := old.settings.PU_TAG_VERSION
	if c.pendingTag != "" {
		tag = c.pendingTag
	}
	data = keepInstalledTag(data, tag)
	next, err := parseSettings(c.config.EnvFilePath, data)
	if err != nil {
		return nil, err
	}
	if err := checkTransportSettings(next, c.restClient != nil, c.mqttClient != nil); err != nil {
		return nil, err
	}
	oldID, _ := old.settings.UnitUUID()
	newID, _ := next.UnitUUID()
	if oldID != newID {
		return nil, errors.New("downloaded environment identifies a different Unit")
	}
	topics := old.topics
	sourceChanged := old.settings.PU_DOMAIN != next.PU_DOMAIN || old.settings.PU_HTTP_TYPE != next.PU_HTTP_TYPE || old.settings.PU_AUTH_TOKEN != next.PU_AUTH_TOKEN
	if sourceChanged && c.cancelControls != nil {
		topics, err = c.fetchTopics(ctx, next)
		if err != nil {
			return nil, err
		}
	}
	c.routing.Lock()
	defer c.routing.Unlock()
	reconnect := c.cancelControls != nil && (sourceChanged || mqttSettingsChanged(old.settings, next))
	if reconnect {
		if err := c.mqttClient.Connect(ctx, next.clone(), topics.subscriptions()); err != nil {
			return nil, fmt.Errorf("apply new MQTT settings: %w", err)
		}
	}
	if err := writeFileAtomic(c.config.EnvFilePath, data, 0600); err != nil {
		if reconnect {
			rollbackContext, cancel := context.WithTimeout(context.Background(), mqttDeadline)
			defer cancel()
			if rollbackErr := c.mqttClient.Connect(rollbackContext, old.settings.clone(), old.topics.subscriptions()); rollbackErr != nil {
				_ = c.mqttClient.Disconnect(rollbackContext)
				return nil, errors.Join(err, fmt.Errorf("restore MQTT connection: %w", rollbackErr))
			}
		}
		return nil, err
	}
	// A process keeps reporting its own running version until it actually restarts.
	next.PU_TAG_VERSION = old.settings.PU_TAG_VERSION
	c.active.Store(&runtimeConfig{next, topics})
	c.lastState.Store(0)
	c.logger.refreshLimit()
	return next, nil
}

func mqttSettingsChanged(old, next *Settings) bool {
	return old.PU_MQTT_HOST != next.PU_MQTT_HOST || old.PU_MQTT_PORT != next.PU_MQTT_PORT ||
		old.PU_MQTT_KEEPALIVE != next.PU_MQTT_KEEPALIVE || old.PU_MQTT_PING_INTERVAL != next.PU_MQTT_PING_INTERVAL
}

func (c *PepeunitClient) PublishToTopics(ctx context.Context, topicKey string, message any) error {
	var payload []byte
	switch message := message.(type) {
	case []byte:
		payload = message
	case string:
		payload = []byte(message)
	default:
		var err error
		payload, err = json.Marshal(message)
		if err != nil {
			return err
		}
	}
	if len(payload) > maxMQTTPayload {
		return errors.New("MQTT message exceeds the payload size limit")
	}
	if c.mqttClient == nil {
		return errors.New("MQTT client is not enabled")
	}
	c.routing.RLock()
	defer c.routing.RUnlock()
	output, present := c.active.Load().topics.Output[topicKey]
	if !present {
		return fmt.Errorf("unknown output %q", topicKey)
	}
	return c.mqttClient.PublishMessage(ctx, output.Topic, payload, output.QoS)
}

var commandInputs = map[string]string{
	"update": "Update", "env_update": "EnvUpdate", "io_topics_update": "IOTopicsUpdate", "log_sync": "LogSync", "reset": "Reset",
}

func (c *PepeunitClient) handleInput(message MQTTMessage) {
	var session *mqttSession
	if builtin, ok := c.mqttClient.(*PepeunitMQTTClient); ok {
		session = builtin.current()
		if session == nil || !session.ready.Load() {
			return
		}
	}
	name, found := c.active.Load().topics.InputName(message.Topic)
	if !found {
		return
	}
	message.Name = name
	c.logger.record(LogLevelDebug, "mqtt", fmt.Sprintf("input %s (%d bytes)", name, len(message.Payload)), true, true)
	if command, reserved := commandInputs[name]; reserved {
		if len(message.Payload) > 16*1024 {
			c.reportError("mqtt", "command payload too large for "+name, fmt.Errorf("command payload too large for %s", name), true)
			return
		}
		var input UpdateCommand
		if err := json.Unmarshal(message.Payload, &input); err != nil || input.Command != command {
			c.reportError("mqtt", "invalid command payload for "+name, fmt.Errorf("invalid command payload for %s", name), true)
			return
		}
		c.mu.RLock()
		controls := c.controls
		c.mu.RUnlock()
		if controls == nil {
			return
		}
		select {
		case controls <- queuedControl{command: input, session: session}:
		default:
			c.reportError("mqtt", "Unit command queue is full", errors.New("Unit command queue is full"), true)
		}
		return
	}
	c.mu.RLock()
	handler := c.inputHandler
	c.mu.RUnlock()
	if handler != nil {
		handler(message)
	}
}

func (c *PepeunitClient) runControls(ctx context.Context, controls <-chan queuedControl) {
	for {
		select {
		case <-ctx.Done():
			return
		case queued := <-controls:
			if ctx.Err() != nil {
				return
			}
			if builtin, ok := c.mqttClient.(*PepeunitMQTTClient); ok &&
				(queued.session == nil || queued.session != builtin.current() || !queued.session.ready.Load()) {
				continue
			}
			input := queued.command
			c.logger.record(LogLevelInfo, "mqtt", input.Command+" started", true, true)
			var err error
			switch input.Command {
			case "Update":
				err = c.PerformUpdate(ctx, input)
			case "EnvUpdate":
				err = c.RefreshEnvironment(ctx)
			case "IOTopicsUpdate":
				err = c.refreshTopicsWithRetry(ctx)
			case "LogSync":
				err = c.syncLogs(ctx)
			case "Reset":
				err = c.reset(ctx)
			}
			if err != nil {
				c.reportError("mqtt", input.Command+" failed", err, true)
			} else {
				c.logger.record(LogLevelInfo, "mqtt", input.Command+" completed", true, true)
			}
		}
	}
}

func (c *PepeunitClient) syncLogs(ctx context.Context) error {
	entries := c.logger.entriesSnapshot()
	for len(entries) > 0 {
		size := len(entries)
		if size > 32 {
			size = 32
		}
		if err := c.PublishToTopics(ctx, "log", entries[:size]); err != nil {
			return err
		}
		entries = entries[size:]
	}
	return nil
}

func (c *PepeunitClient) PublishState(ctx context.Context) error {
	return c.PublishToTopics(ctx, "state", c.systemState(ctx))
}

func (c *PepeunitClient) RunMainCycle(ctx context.Context, outputHandler func(*PepeunitClient)) {
	c.mu.Lock()
	if c.cancelMain != nil {
		c.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	c.cancelMain = cancel
	if outputHandler != nil {
		c.outputHandler = outputHandler
	}
	c.mu.Unlock()
	defer func() {
		cancel()
		c.mu.Lock()
		c.cancelMain = nil
		c.mu.Unlock()
	}()

	for ctx.Err() == nil {
		if c.mqttClient != nil {
			if _, hasState := c.active.Load().topics.Output["state"]; hasState {
				last := time.Unix(0, c.lastState.Load())
				if time.Since(last) >= time.Duration(c.currentSettings().PU_STATE_SEND_INTERVAL)*time.Second {
					c.lastState.Store(time.Now().UnixNano())
					if err := c.PublishState(ctx); err != nil {
						c.reportError("mqtt", "state publication failed", err, false)
					}
				}
			}
		}
		c.mu.RLock()
		handler, speed := c.outputHandler, c.config.CycleSpeed
		c.mu.RUnlock()
		if handler != nil {
			handler(c)
		}
		timer := time.NewTimer(speed)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (c *PepeunitClient) SetCycleSpeed(speed time.Duration) error {
	if speed <= 0 {
		return errors.New("cycle speed must be positive")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.config.CycleSpeed = speed
	return nil
}

func (c *PepeunitClient) StopMainCycle() {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.cancelMain != nil {
		c.cancelMain()
	}
}

func (c *PepeunitClient) SetMQTTInputHandler(handler MQTTInputHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inputHandler = handler
}

func (c *PepeunitClient) SetOutputHandler(handler func(*PepeunitClient)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.outputHandler = handler
}

func (c *PepeunitClient) SetEnvironmentHandler(handler func(*Settings)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.environmentHandler = handler
}

func (c *PepeunitClient) SetErrorHandler(handler func(error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.errorHandler = handler
}

func (c *PepeunitClient) reportError(component, message string, err error, flush bool) {
	c.logger.record(LogLevelError, component, message, true, flush)
	c.notifyError(err)
}

func (c *PepeunitClient) notifyError(err error) {
	c.mu.RLock()
	handler := c.errorHandler
	c.mu.RUnlock()
	if handler != nil {
		handler(err)
	}
}

func (c *PepeunitClient) GetUnitUUID() (string, error) { return c.currentSettings().UnitUUID() }
func (c *PepeunitClient) GetSettings() *Settings       { return c.currentSettings().clone() }
func (c *PepeunitClient) GetIOTopics() IOTopics        { return c.active.Load().topics.clone() }
func (c *PepeunitClient) GetLogger() *Logger           { return c.logger }
func (c *PepeunitClient) GetMQTTClient() MQTTClient    { return c.mqttClient }
func (c *PepeunitClient) GetRESTClient() RESTClient    { return c.restClient }

func (c *PepeunitClient) SetStateStorage(ctx context.Context, state string) error {
	if c.restClient == nil {
		return errors.New("REST client is not enabled")
	}
	return c.restClient.SetStateStorage(ctx, c.GetSettings(), state)
}

func (c *PepeunitClient) GetStateStorage(ctx context.Context) (string, error) {
	if c.restClient == nil {
		return "", errors.New("REST client is not enabled")
	}
	return c.restClient.GetStateStorage(ctx, c.GetSettings())
}

func (c *PepeunitClient) DownloadEnv(ctx context.Context, filePath string) error {
	if c.restClient == nil {
		return errors.New("REST client is not enabled")
	}
	if filepath.Clean(filePath) == filepath.Clean(c.config.EnvFilePath) {
		return c.RefreshEnvironment(ctx)
	}
	data, err := c.restClient.GetEnvironment(ctx, c.GetSettings())
	if err != nil {
		return err
	}
	if _, err := ParseEnv(data); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(filePath), 0755); err != nil {
		return err
	}
	return writeFileAtomic(filePath, data, 0600)
}
