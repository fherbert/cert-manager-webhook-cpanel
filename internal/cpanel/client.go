package cpanel

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Client struct {
	endpoint      string
	username      string
	token         string
	client        *http.Client
	recordCache   map[string]time.Time // cache of recently added records (key: zone:name:value)
	recordCacheMu sync.RWMutex
}

type Config struct {
	Endpoint string
	Username string
	Token    string
}

func NewClient(cfg Config) *Client {
	return &Client{
		endpoint:    strings.TrimSuffix(cfg.Endpoint, "/"),
		username:    cfg.Username,
		token:       cfg.Token,
		recordCache: make(map[string]time.Time),
		client: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

type uapiResponse struct {
	Status   int             `json:"status"`
	Errors   []string        `json:"errors"`
	Messages []string        `json:"messages"`
	Metadata json.RawMessage `json:"metadata"`
	Warnings []string        `json:"warnings"`
	Data     json.RawMessage `json:"data"`
}

type zoneRecord struct {
	RecordType string   `json:"record_type"`
	LineIndex  *int     `json:"line_index"`
	NameB64    string   `json:"dname_b64"`
	DataB64    []string `json:"data_b64"`
	Name       string   `json:"dname"`
	Data       []string `json:"data"`
	TXTData    string   `json:"txtdata"`
}

func (c *Client) AddTXTRecord(zone, name, value string, ttl int) error {
	cacheKey := fmt.Sprintf("%s:%s:%s", zone, name, value)

	// Check in-memory cache first (prevents race condition duplicates)
	c.recordCacheMu.RLock()
	if addedAt, exists := c.recordCache[cacheKey]; exists {
		// Record was added recently (within last 60 seconds), consider it exists
		if time.Since(addedAt) < 60*time.Second {
			c.recordCacheMu.RUnlock()
			return nil
		}
	}
	c.recordCacheMu.RUnlock()

	records, err := c.parseZone(zone)
	if err != nil {
		return fmt.Errorf("failed to parse zone: %w", err)
	}

	matches, err := matchingTXTRecords(records, zone, name, value)
	if err != nil {
		return fmt.Errorf("failed to fetch existing records: %w", err)
	}

	if len(matches) > 0 {
		c.recordCacheMu.Lock()
		c.recordCache[cacheKey] = time.Now()
		c.recordCacheMu.Unlock()
		return nil
	}

	serial, err := zoneSerial(records)
	if err != nil {
		return fmt.Errorf("failed to get zone serial: %w", err)
	}

	record := map[string]interface{}{
		"dname":       name,
		"ttl":         ttl,
		"record_type": "TXT",
		"data":        []string{value},
	}

	recordJSON, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("failed to marshal record: %w", err)
	}

	params := url.Values{}
	params.Set("zone", zone)
	params.Set("serial", serial)
	params.Set("add", string(recordJSON))

	err = c.callUAPI("DNS", "mass_edit_zone", params)
	if err != nil {
		return err
	}

	// Add to cache after successful addition
	c.recordCacheMu.Lock()
	c.recordCache[cacheKey] = time.Now()
	// Clean up old cache entries (older than 5 minutes)
	for k, t := range c.recordCache {
		if time.Since(t) > 5*time.Minute {
			delete(c.recordCache, k)
		}
	}
	c.recordCacheMu.Unlock()

	return nil
}

func (c *Client) DeleteTXTRecord(zone, name, value string) error {
	cacheKey := fmt.Sprintf("%s:%s:%s", zone, name, value)

	records, err := c.parseZone(zone)
	if err != nil {
		return fmt.Errorf("failed to parse zone: %w", err)
	}

	matches, err := matchingTXTRecords(records, zone, name, value)
	if err != nil {
		return err
	}

	if len(matches) > 0 {
		serial, err := zoneSerial(records)
		if err != nil {
			return fmt.Errorf("failed to get zone serial: %w", err)
		}

		params := url.Values{}
		params.Set("zone", zone)
		params.Set("serial", serial)
		for _, record := range matches {
			if record.LineIndex == nil || *record.LineIndex < 0 {
				return fmt.Errorf("matching TXT record has no valid line index")
			}
			params.Add("remove", strconv.Itoa(*record.LineIndex))
		}

		if err := c.callUAPI("DNS", "mass_edit_zone", params); err != nil {
			return err
		}
	}

	c.recordCacheMu.Lock()
	delete(c.recordCache, cacheKey)
	c.recordCacheMu.Unlock()

	return nil
}

func (c *Client) parseZone(zone string) ([]zoneRecord, error) {
	params := url.Values{}
	params.Set("zone", zone)

	resp, err := c.callUAPIWithResponse("DNS", "parse_zone", params)
	if err != nil {
		return nil, err
	}

	var records []zoneRecord
	if err := json.Unmarshal(resp.Data, &records); err != nil {
		return nil, fmt.Errorf("failed to unmarshal data: %w", err)
	}
	return records, nil
}

func zoneSerial(records []zoneRecord) (string, error) {
	for _, record := range records {
		if record.RecordType != "SOA" || len(record.DataB64) < 3 {
			continue
		}

		serial, err := base64.StdEncoding.DecodeString(record.DataB64[2])
		if err != nil {
			return "", fmt.Errorf("invalid SOA serial: %w", err)
		}
		if _, err := strconv.ParseUint(string(serial), 10, 64); err != nil {
			return "", fmt.Errorf("invalid SOA serial: %w", err)
		}
		return string(serial), nil
	}

	return "", fmt.Errorf("SOA record not found in zone")
}

func matchingTXTRecords(records []zoneRecord, zone, name, value string) ([]zoneRecord, error) {
	owner := absoluteName(zone, name)
	var matches []zoneRecord
	for _, record := range records {
		if record.RecordType != "TXT" || (record.Name == "" && record.NameB64 == "") {
			continue
		}

		recordName := record.Name
		if record.NameB64 != "" {
			decoded, err := base64.StdEncoding.DecodeString(record.NameB64)
			if err != nil {
				return nil, fmt.Errorf("invalid TXT owner: %w", err)
			}
			recordName = string(decoded)
		}
		if !strings.EqualFold(absoluteName(zone, recordName), owner) {
			continue
		}

		txt := record.TXTData
		if record.DataB64 != nil {
			var data strings.Builder
			for _, chunk := range record.DataB64 {
				decoded, err := base64.StdEncoding.DecodeString(chunk)
				if err != nil {
					return nil, fmt.Errorf("invalid TXT data: %w", err)
				}
				data.Write(decoded)
			}
			txt = data.String()
		} else if len(record.Data) > 0 {
			txt = strings.Join(record.Data, "")
		}

		if txt == value {
			matches = append(matches, record)
		}
	}

	return matches, nil
}

func absoluteName(zone, name string) string {
	if strings.HasSuffix(name, ".") {
		return name
	}
	zone = strings.TrimSuffix(zone, ".") + "."
	if name == "" || name == "@" {
		return zone
	}
	return name + "." + zone
}

func (c *Client) callUAPI(module, function string, params url.Values) error {
	_, err := c.callUAPIWithResponse(module, function, params)
	return err
}

func (c *Client) callUAPIWithResponse(module, function string, params url.Values) (*uapiResponse, error) {
	apiURL := fmt.Sprintf("%s/execute/%s/%s", c.endpoint, module, function)

	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Authorization", fmt.Sprintf("cpanel %s:%s", c.username, c.token))
	req.URL.RawQuery = params.Encode()

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to execute request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code: %d, body: %s", resp.StatusCode, string(body))
	}

	var apiResp uapiResponse
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&apiResp); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w, body: %s", err, string(body))
	}

	if apiResp.Status != 1 {
		errMsg := "unknown error"
		if len(apiResp.Errors) > 0 {
			errMsg = strings.Join(apiResp.Errors, "; ")
		}
		return nil, fmt.Errorf("cPanel API error: %s, status: %d, messages: %v, response body: %s",
			errMsg, apiResp.Status, apiResp.Messages, string(body))
	}

	return &apiResp, nil
}
