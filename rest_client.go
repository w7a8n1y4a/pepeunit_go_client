package pepeunit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxAssetBytes = 512 * 1024 * 1024

type PepeunitRESTClient struct {
	mu         sync.RWMutex
	httpClient *http.Client
}

type APIError struct {
	StatusCode int
	ErrorCode  any
	Detail     any
}

func (err *APIError) Error() string {
	return fmt.Sprintf("Pepeunit API returned HTTP %d (code %v): %v", err.StatusCode, err.ErrorCode, err.Detail)
}

type Firmware struct {
	UUID    string `json:"uuid"`
	TagName string `json:"tag_name"`
}

func NewPepeunitRESTClient() *PepeunitRESTClient {
	return &PepeunitRESTClient{httpClient: &http.Client{Timeout: 30 * time.Second}}
}

func (c *PepeunitRESTClient) GetHTTPClient() *http.Client {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.httpClient
}

func (c *PepeunitRESTClient) SetHTTPClient(client *http.Client) {
	if client != nil {
		c.mu.Lock()
		c.httpClient = client
		c.mu.Unlock()
	}
}

func (c *PepeunitRESTClient) request(ctx context.Context, settings *Settings, method, path, accept string, body io.Reader) (*http.Response, error) {
	origin, err := settings.origin()
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, method, origin.String()+"/api/v1"+path, body)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", accept)
	request.Header.Set("X-Auth-Token", settings.PU_AUTH_TOKEN)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	return c.send(request, origin)
}

func (c *PepeunitRESTClient) unitRequest(ctx context.Context, s *Settings, method, path, accept string, body io.Reader) (*http.Response, error) {
	id, err := s.UnitUUID()
	if err != nil {
		return nil, err
	}
	return c.request(ctx, s, method, "/units/"+id+"/"+path, accept, body)
}

func (c *PepeunitRESTClient) send(request *http.Request, origin *url.URL) (*http.Response, error) {
	provided := c.GetHTTPClient()
	client := *provided
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		if !validHTTP(next.URL) {
			return errors.New("invalid HTTP redirect")
		}
		if provided.CheckRedirect != nil {
			if err := provided.CheckRedirect(next, via); err != nil {
				return err
			}
		}
		if !sameOrigin(next.URL, origin) || !sameOrigin(via[len(via)-1].URL, origin) {
			next.Header.Del("X-Auth-Token")
			next.Header.Del("Authorization")
		}
		return nil
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		defer response.Body.Close()
		apiError := &APIError{StatusCode: response.StatusCode}
		var body struct {
			ErrorCode any `json:"error_code"`
			Detail    any `json:"detail"`
		}
		_ = json.NewDecoder(io.LimitReader(response.Body, 64*1024)).Decode(&body)
		apiError.ErrorCode, apiError.Detail = body.ErrorCode, body.Detail
		return nil, apiError
	}
	return response, nil
}

func validHTTP(target *url.URL) bool {
	return target != nil && target.User == nil && target.Hostname() != "" && (target.Scheme == "http" || target.Scheme == "https")
}

func sameOrigin(a, b *url.URL) bool {
	if !validHTTP(a) || !validHTTP(b) || a.Scheme != b.Scheme || !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	port := func(target *url.URL) string {
		if target.Port() != "" {
			return target.Port()
		}
		if target.Scheme == "https" {
			return "443"
		}
		return "80"
	}
	return port(a) == port(b)
}

func (c *PepeunitRESTClient) GetEnvironment(ctx context.Context, settings *Settings) ([]byte, error) {
	response, err := c.unitRequest(ctx, settings, http.MethodGet, "env", "text/plain", nil)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	return readLimited(response.Body, maxConfigBytes)
}

func (c *PepeunitRESTClient) GetIOTopics(ctx context.Context, settings *Settings) ([]byte, error) {
	response, err := c.unitRequest(ctx, settings, http.MethodGet, "topics", "application/yaml", nil)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	return readLimited(response.Body, maxConfigBytes)
}

func (c *PepeunitRESTClient) GetEnvironmentMaxSize(ctx context.Context, settings *Settings) (int64, error) {
	response, err := c.unitRequest(ctx, settings, http.MethodGet, "env/max-size", "application/json", nil)
	var maximum struct {
		MaxChars int64 `json:"max_chars"`
	}
	err = decodeResponse(response, err, &maximum)
	return maximum.MaxChars, err
}

func (c *PepeunitRESTClient) GetFirmware(ctx context.Context, settings *Settings) (Firmware, error) {
	response, err := c.unitRequest(ctx, settings, http.MethodGet, "firmware", "application/json", nil)
	var firmware Firmware
	err = decodeResponse(response, err, &firmware)
	return firmware, err
}

func (c *PepeunitRESTClient) DownloadUpdate(ctx context.Context, settings *Settings, assetURL, path string) error {
	target, err := url.Parse(assetURL)
	if err != nil || !validHTTP(target) {
		return errors.New("invalid update asset URL")
	}
	origin, err := settings.origin()
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return err
	}
	request.Header.Set("Accept", "application/octet-stream")
	if sameOrigin(target, origin) {
		request.Header.Set("Authorization", "Bearer "+settings.PU_AUTH_TOKEN)
	}
	response, err := c.send(request, origin)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	return writeFromReaderAtomic(path, response.Body, 0600, maxAssetBytes)
}

func writeFromReaderAtomic(path string, input io.Reader, mode os.FileMode, limit int64) error {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	file, err := os.CreateTemp(parent, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	count, err := io.Copy(file, io.LimitReader(input, limit+1))
	if err == nil && count > limit {
		err = fmt.Errorf("file exceeds the %d byte limit", limit)
	}
	if err == nil {
		err = file.Chmod(mode)
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	syncDirectory(path)
	return nil
}

func (c *PepeunitRESTClient) SetStateStorage(ctx context.Context, settings *Settings, state string) error {
	data, _ := json.Marshal(map[string]string{"state": state})
	response, err := c.unitRequest(ctx, settings, http.MethodPut, "storage", "application/json", bytes.NewReader(data))
	if err != nil {
		return err
	}
	return response.Body.Close()
}

func (c *PepeunitRESTClient) GetStateStorage(ctx context.Context, settings *Settings) (string, error) {
	response, err := c.unitRequest(ctx, settings, http.MethodGet, "storage", "application/json", nil)
	var state string
	err = decodeResponse(response, err, &state)
	return state, err
}

func (c *PepeunitRESTClient) GetInputByOutput(ctx context.Context, settings *Settings, topic string, limit, offset int) (map[string]any, error) {
	id, err := topicUUID(topic)
	if err != nil {
		return nil, err
	}
	query := pageQuery(limit, offset)
	query.Set("output_uuid", id)
	query.Set("order_by_create_date", "desc")
	return c.getPage(ctx, settings, "/unit-io?"+query.Encode())
}

func (c *PepeunitRESTClient) GetUnitsByIOs(ctx context.Context, settings *Settings, ids []string, limit, offset int) (map[string]any, error) {
	if len(ids) == 0 {
		return map[string]any{"count": 0, "units": []any{}}, nil
	}
	query := pageQuery(limit, offset)
	query.Set("is_include_output_unit_ios", "true")
	for _, id := range ids {
		if !uuidPattern.MatchString(id) {
			return nil, errors.New("invalid UnitIO UUID")
		}
		query.Add("unit_io_uuids", id)
	}
	return c.getPage(ctx, settings, "/units?"+query.Encode())
}

func pageQuery(limit, offset int) url.Values {
	return url.Values{"limit": {strconv.Itoa(limit)}, "offset": {strconv.Itoa(offset)}}
}

func (c *PepeunitRESTClient) getPage(ctx context.Context, settings *Settings, path string) (map[string]any, error) {
	response, err := c.request(ctx, settings, http.MethodGet, path, "application/json", nil)
	var result map[string]any
	err = decodeResponse(response, err, &result)
	return result, err
}

func decodeResponse(response *http.Response, err error, target any) error {
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, err := readLimited(response.Body, maxConfigBytes)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}
