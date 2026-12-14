package pepeunit

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxConfigBytes = 4 * 1024 * 1024

var envName = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]*$")
var uuidPattern = regexp.MustCompile("^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$")

// Settings is a snapshot of the Unit environment.
type Settings struct {
	EnvFilePath            string `json:"-"`
	PU_DOMAIN              string
	PU_HTTP_TYPE           string
	PU_MQTT_HOST           string
	PU_MQTT_PORT           int
	PU_MQTT_PING_INTERVAL  int
	PU_MQTT_KEEPALIVE      int
	PU_AUTH_TOKEN          string
	PU_SECRET_KEY          string
	PU_ENCRYPT_KEY         string
	PU_STATE_SEND_INTERVAL int
	PU_MIN_LOG_LEVEL       string
	PU_MAX_LOG_LENGTH      int
	PU_TAG_VERSION         string
	values                 map[string]any
}

func defaultSettings(path string) *Settings {
	return &Settings{EnvFilePath: path, PU_HTTP_TYPE: "https", PU_MQTT_PORT: 1883,
		PU_MQTT_PING_INTERVAL: 20, PU_MQTT_KEEPALIVE: 60, PU_STATE_SEND_INTERVAL: 60,
		PU_MIN_LOG_LEVEL: "Debug", PU_MAX_LOG_LENGTH: 64}
}

// LoadSettings reads the dotenv format produced by the Pepeunit V1 API.
func LoadSettings(path string) (*Settings, error) {
	data, err := readConfig(path)
	if err != nil {
		return nil, err
	}
	return parseSettings(path, data)
}

func readConfig(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return readLimited(file, maxConfigBytes)
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	return data, nil
}

// ParseEnv decodes the typed literals in a V1 dotenv document.
func ParseEnv(data []byte) (map[string]any, error) {
	if !utf8.Valid(data) || len(data) > maxConfigBytes {
		return nil, errors.New("invalid dotenv encoding or size")
	}
	values := make(map[string]any)
	for index, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, literal, found := strings.Cut(line, "=")
		if !found || !envName.MatchString(name) {
			return nil, fmt.Errorf("dotenv line %d: invalid variable name", index+1)
		}
		if _, exists := values[name]; exists {
			return nil, fmt.Errorf("dotenv line %d: duplicate variable", index+1)
		}
		value, err := parseEnvValue(literal)
		if err != nil {
			return nil, fmt.Errorf("dotenv line %d: invalid value for %s", index+1, name)
		}
		values[name] = value
	}
	return values, nil
}

func parseEnvValue(literal string) (any, error) {
	switch {
	case strings.HasPrefix(literal, "\""):
		var value string
		err := json.Unmarshal([]byte(literal), &value)
		return value, err
	case strings.HasPrefix(literal, "'"):
		if len(literal) < 2 || !strings.HasSuffix(literal, "'") {
			return nil, errors.New("unterminated quoted value")
		}
		content := literal[1 : len(literal)-1]
		var decoded strings.Builder
		for i := 0; i < len(content); i++ {
			if content[i] == '\\' && i+1 < len(content) && (content[i+1] == '\\' || content[i+1] == '\'') {
				i++
			}
			decoded.WriteByte(content[i])
		}
		value, err := decodeEnvJSON(decoded.String())
		switch value.(type) {
		case []any, map[string]any:
			return value, err
		}
		return nil, errors.New("expected a JSON array or object")
	}
	for _, char := range literal {
		if !unicode.IsLetter(char) && !unicode.IsNumber(char) && !strings.ContainsRune("_@%+:,./=-", char) {
			return nil, errors.New("invalid unquoted value")
		}
	}
	if json.Valid([]byte(literal)) {
		return decodeEnvJSON(literal)
	}
	return literal, nil
}

func decodeEnvJSON(literal string) (any, error) {
	decoder := json.NewDecoder(strings.NewReader(literal))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, errors.New("trailing content after dotenv value")
	}
	return value, nil
}

func parseSettings(path string, data []byte) (*Settings, error) {
	values, err := ParseEnv(data)
	if err != nil {
		return nil, err
	}
	return settingsFromValues(path, values)
}

func settingsFromValues(path string, values map[string]any) (*Settings, error) {
	defaults := defaultSettings(path)
	builtin := make(map[string]any)
	// JSON null otherwise leaves a Go scalar unchanged without reporting a type error.
	for name := range defaults.All() {
		if value, exists := values[name]; exists {
			if value == nil {
				return nil, fmt.Errorf("%s cannot be null", name)
			}
			builtin[name] = value
		}
	}
	data, err := json.Marshal(builtin)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, defaults); err != nil {
		return nil, fmt.Errorf("invalid Unit settings: %w", err)
	}
	if defaults.PU_HTTP_TYPE != "https" && defaults.PU_HTTP_TYPE != "http" {
		return nil, errors.New("PU_HTTP_TYPE must be http or https")
	}
	if defaults.PU_MQTT_PORT < 1 || defaults.PU_MQTT_PORT > 65535 {
		return nil, errors.New("PU_MQTT_PORT must be between 1 and 65535")
	}
	for name, value := range map[string]int{
		"PU_MQTT_PING_INTERVAL":  defaults.PU_MQTT_PING_INTERVAL,
		"PU_MQTT_KEEPALIVE":      defaults.PU_MQTT_KEEPALIVE,
		"PU_STATE_SEND_INTERVAL": defaults.PU_STATE_SEND_INTERVAL,
	} {
		if value < 1 || value > 600 {
			return nil, fmt.Errorf("%s must be between 1 and 600 seconds", name)
		}
	}
	if defaults.PU_MAX_LOG_LENGTH < 0 || int64(defaults.PU_MAX_LOG_LENGTH) > 2147483647 {
		return nil, errors.New("PU_MAX_LOG_LENGTH is outside the permitted range")
	}
	if _, valid := logLevels[LogLevel(defaults.PU_MIN_LOG_LEVEL)]; !valid {
		return nil, errors.New("PU_MIN_LOG_LEVEL is invalid")
	}
	for name, limit := range map[string]int{"PU_DOMAIN": 128, "PU_MQTT_HOST": 128, "PU_AUTH_TOKEN": 163,
		"PU_SECRET_KEY": 44, "PU_ENCRYPT_KEY": 44, "PU_TAG_VERSION": 1024} {
		if value, exists := values[name]; exists {
			if str, ok := value.(string); !ok || utf8.RuneCountInString(str) > limit {
				return nil, fmt.Errorf("%s exceeds its V1 field limit", name)
			}
		}
	}
	defaults.values = values
	return defaults, nil
}

// UnitUUID reads the Unit identifier for REST routing. The server verifies the token.
func (s *Settings) UnitUUID() (string, error) {
	parts := strings.Split(s.PU_AUTH_TOKEN, ".")
	if len(parts) != 3 || parts[0] == "" || parts[2] == "" {
		return "", errors.New("invalid Unit JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return "", errors.New("invalid Unit JWT payload")
	}
	var claims struct {
		UUID string `json:"uuid"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Type != "Unit" || !uuidPattern.MatchString(claims.UUID) {
		return "", errors.New("JWT must identify a Unit")
	}
	return strings.ToLower(claims.UUID), nil
}

func (s *Settings) origin() (*url.URL, error) {
	domain := s.PU_DOMAIN
	if strings.Count(domain, ":") > 1 && !strings.HasPrefix(domain, "[") {
		domain = "[" + domain + "]"
	}
	origin, err := url.Parse(s.PU_HTTP_TYPE + "://" + domain)
	if err != nil || origin.Hostname() == "" || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" {
		return nil, errors.New("PU_DOMAIN must be an instance host or host:port")
	}
	return origin, nil
}

// All returns a detached map of built-in and application settings.
func (s *Settings) All() map[string]any {
	values := cloneEnv(s.values)
	for key, value := range map[string]any{
		"PU_DOMAIN": s.PU_DOMAIN, "PU_HTTP_TYPE": s.PU_HTTP_TYPE, "PU_MQTT_HOST": s.PU_MQTT_HOST,
		"PU_MQTT_PORT": s.PU_MQTT_PORT, "PU_MQTT_PING_INTERVAL": s.PU_MQTT_PING_INTERVAL, "PU_MQTT_KEEPALIVE": s.PU_MQTT_KEEPALIVE,
		"PU_AUTH_TOKEN": s.PU_AUTH_TOKEN, "PU_SECRET_KEY": s.PU_SECRET_KEY, "PU_ENCRYPT_KEY": s.PU_ENCRYPT_KEY,
		"PU_STATE_SEND_INTERVAL": s.PU_STATE_SEND_INTERVAL, "PU_MIN_LOG_LEVEL": s.PU_MIN_LOG_LEVEL,
		"PU_MAX_LOG_LENGTH": s.PU_MAX_LOG_LENGTH, "PU_TAG_VERSION": s.PU_TAG_VERSION,
	} {
		values[key] = value
	}
	return values
}

func cloneEnv(source map[string]any) map[string]any {
	values := make(map[string]any, len(source))
	for name, value := range source {
		values[name] = cloneEnvValue(value)
	}
	return values
}

func cloneEnvValue(value any) any {
	switch value := value.(type) {
	case map[string]any:
		return cloneEnv(value)
	case []any:
		copy := make([]any, len(value))
		for i := range value {
			copy[i] = cloneEnvValue(value[i])
		}
		return copy
	default:
		return value
	}
}

func (s *Settings) Get(key string) (any, bool) {
	value, found := s.All()[key]
	return value, found
}

func (s *Settings) GetString(key string) (string, bool) {
	value, _ := s.Get(key)
	text, ok := value.(string)
	return text, ok
}

func (s *Settings) GetInt(key string) (int, bool) {
	value, _ := s.Get(key)
	switch number := value.(type) {
	case int:
		return number, true
	case json.Number:
		integer, err := strconv.Atoi(number.String())
		return integer, err == nil
	default:
		return 0, false
	}
}

func (s *Settings) Has(key string) bool {
	_, found := s.Get(key)
	return found
}

func (s *Settings) clone() *Settings {
	copy := *s
	copy.values = cloneEnv(s.values)
	return &copy
}

// keepInstalledTag edits the downloaded dotenv, preserving its other literals.
func keepInstalledTag(data []byte, tag string) []byte {
	encoded, _ := json.Marshal(tag)
	var updated bytes.Buffer
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(line) == 0 || bytes.HasPrefix(line, []byte("PU_TAG_VERSION=")) {
			continue
		}
		updated.Write(line)
		updated.WriteByte('\n')
	}
	updated.WriteString("PU_TAG_VERSION=")
	updated.Write(encoded)
	updated.WriteByte('\n')
	return updated.Bytes()
}
