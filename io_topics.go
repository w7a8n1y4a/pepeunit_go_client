package pepeunit

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

type IOTopic struct {
	Topic string `yaml:"topic"`
	QoS   byte   `yaml:"qos,omitempty"`
}

type IOTopics struct {
	Version int                `yaml:"version"`
	Input   map[string]IOTopic `yaml:"input"`
	Output  map[string]IOTopic `yaml:"output"`
}

var ioName = regexp.MustCompile("^[A-Za-z0-9_.-]+$")

// ParseIOTopics reads the V1 topic addresses and their exact MQTT QoS.
func ParseIOTopics(data []byte) (IOTopics, error) {
	var topics IOTopics
	if len(data) > maxConfigBytes {
		return topics, errors.New("io_topics.yml exceeds the configured size limit")
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&topics); err != nil {
		return topics, fmt.Errorf("invalid io_topics.yml: %w", err)
	}
	if err := decoder.Decode(new(yaml.Node)); err != io.EOF {
		return topics, errors.New("io_topics.yml must contain one document")
	}
	if topics.Version != 1 || topics.Input == nil || topics.Output == nil {
		return topics, errors.New("io_topics.yml must provide version 1, input and output")
	}
	count := len(topics.Input) + len(topics.Output)
	addresses := make(map[string]struct{}, count)
	names := make(map[string]struct{}, count)
	for _, direction := range []map[string]IOTopic{topics.Input, topics.Output} {
		for name, entry := range direction {
			if !ioName.MatchString(name) || entry.QoS > 1 {
				return topics, fmt.Errorf("invalid topic name or QoS for %q", name)
			}
			if _, err := topicUUID(entry.Topic); err != nil {
				return topics, fmt.Errorf("invalid address for %q: %w", name, err)
			}
			if _, duplicate := addresses[entry.Topic]; duplicate {
				return topics, fmt.Errorf("duplicate MQTT address for %q", name)
			}
			if _, duplicate := names[name]; duplicate {
				return topics, fmt.Errorf("duplicate I/O name %q", name)
			}
			addresses[entry.Topic] = struct{}{}
			names[name] = struct{}{}
		}
	}
	return topics, nil
}

func topicUUID(topic string) (string, error) {
	domain, id, found := strings.Cut(topic, "/")
	if !found || domain == "" || strings.ContainsAny(domain, "+#\x00 \r\n\t") || !uuidPattern.MatchString(id) {
		return "", errors.New("expected an exact <domain>/<UnitIO UUID> topic")
	}
	return strings.ToLower(id), nil
}

func (t IOTopics) InputName(topic string) (string, bool) {
	for name, entry := range t.Input {
		if entry.Topic == topic {
			return name, true
		}
	}
	return "", false
}

func (t IOTopics) subscriptions() map[string]byte {
	subs := make(map[string]byte, len(t.Input))
	for _, entry := range t.Input {
		subs[entry.Topic] = entry.QoS
	}
	return subs
}

func (t IOTopics) clone() IOTopics {
	return IOTopics{Version: t.Version, Input: cloneMap(t.Input), Output: cloneMap(t.Output)}
}

func cloneMap[K comparable, V any](source map[K]V) map[K]V {
	destination := make(map[K]V, len(source))
	for key, value := range source {
		destination[key] = value
	}
	return destination
}
