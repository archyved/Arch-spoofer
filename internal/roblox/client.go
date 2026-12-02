// Package roblox is a small Open Cloud client. It only uses official,
// API-key authenticated endpoints (no .ROBLOSECURITY cookie):
//
//	POST apis.roblox.com/api-keys/v1/introspect            validate key, owner, scopes
//	GET  apis.roblox.com/assets/v1/assets/{id}             asset metadata   (scope asset:read)
//	GET  apis.roblox.com/asset-delivery-api/v1/assetId/{id} download location (scope legacy-asset:manage)
//	POST apis.roblox.com/assets/v1/assets                  create asset     (scope asset:read+write)
//	GET  apis.roblox.com/assets/v1/operations/{id}          poll creation
//
// Optional: economy.roblox.com/v2/assets/{id}/details — public, unauthenticated
// metadata (creator + asset type). Used only to classify ids; it grants no access.
package roblox

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"time"
)

var (
	ErrRateLimited  = errors.New("rate limited (HTTP 429)")
	ErrForbidden    = errors.New("forbidden: the API key has no access to this asset")
	ErrNotFound     = errors.New("asset not found")
	ErrUnauthorized = errors.New("invalid or expired API key")
	ErrModerated    = errors.New("name or description rejected by moderation")
)

// RateLimitError wraps ErrRateLimited with the server's Retry-After hint.
type RateLimitError struct{ RetryAfter time.Duration }

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("rate limited, retry after %s", e.RetryAfter)
}
func (e *RateLimitError) Unwrap() error { return ErrRateLimited }

// APIError carries a non-2xx response.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.Status, e.Message) }

type Client struct {
	HTTP *http.Client
	// Base URLs (overridable for tests).
	APIs    string
	Economy string
	// Delay between polls of an asset-creation operation.
	PollInterval time.Duration
	UserAgent    string
}

func New() *Client {
	return &Client{
		HTTP:         &http.Client{Timeout: 60 * time.Second},
		APIs:         "https://apis.roblox.com",
		Economy:      "https://economy.roblox.com",
		PollInterval: time.Second,
		UserAgent:    "ArchReuploader/1.0",
	}
}

func (c *Client) do(ctx context.Context, req *http.Request, apiKey string) ([]byte, *http.Response, error) {
	req = req.WithContext(ctx)
	req.Header.Set("User-Agent", c.UserAgent)
	if apiKey != "" {
		req.Header.Set("x-api-key", apiKey)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, resp, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return body, resp, nil
	}
	return body, resp, statusError(resp, body)
}

func statusError(resp *http.Response, body []byte) error {
	msg := errorMessage(body)
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return &RateLimitError{RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	case http.StatusUnauthorized:
		return fmt.Errorf("%w (%s)", ErrUnauthorized, msg)
	case http.StatusForbidden:
		return fmt.Errorf("%w (%s)", ErrForbidden, msg)
	case http.StatusNotFound:
		return fmt.Errorf("%w (%s)", ErrNotFound, msg)
	}
	if isModerationMessage(msg) {
		return fmt.Errorf("%w (%s)", ErrModerated, msg)
	}
	return &APIError{Status: resp.StatusCode, Message: msg}
}

func errorMessage(body []byte) string {
	var v struct {
		Message string `json:"message"`
		Errors  []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(body, &v) == nil {
		if v.Message != "" {
			return v.Message
		}
		if len(v.Errors) > 0 && v.Errors[0].Message != "" {
			return v.Errors[0].Message
		}
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

func isModerationMessage(m string) bool {
	l := strings.ToLower(m)
	return strings.Contains(l, "inappropriate") || strings.Contains(l, "moderat")
}

func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if sec, err := strconv.Atoi(v); err == nil && sec >= 0 {
		return clamp(time.Duration(sec) * time.Second)
	}
	if t, err := http.ParseTime(v); err == nil {
		return clamp(time.Until(t))
	}
	return 2 * time.Second
}

func clamp(d time.Duration) time.Duration {
	if d < time.Second {
		return time.Second
	}
	if d > 2*time.Minute {
		return 2 * time.Minute
	}
	return d
}

// ---------- API key introspection ----------

type KeyScope struct {
	Name       string   `json:"name"`
	Operations []string `json:"operations"`
	UserIDs    []string `json:"userIds,omitempty"`
	GroupIDs   []string `json:"groupIds,omitempty"`
}

type KeyInfo struct {
	Name             string     `json:"name"`
	AuthorizedUserID int64      `json:"authorizedUserId"`
	Scopes           []KeyScope `json:"scopes"`
	Enabled          bool       `json:"enabled"`
	Expired          bool       `json:"expired"`
}

// Has reports whether the key has scope:operation.
func (k *KeyInfo) Has(scope, op string) bool {
	for _, s := range k.Scopes {
		if s.Name == scope {
			for _, o := range s.Operations {
				if o == op {
					return true
				}
			}
		}
	}
	return false
}

func (c *Client) Introspect(ctx context.Context, apiKey string) (*KeyInfo, error) {
	payload, _ := json.Marshal(map[string]string{"apiKey": apiKey})
	req, _ := http.NewRequest("POST", c.APIs+"/api-keys/v1/introspect", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	body, _, err := c.do(ctx, req, "")
	if err != nil {
		return nil, err
	}
	var k KeyInfo
	if err := json.Unmarshal(body, &k); err != nil {
		return nil, err
	}
	return &k, nil
}

// ---------- Asset metadata ----------

type Creator struct {
	Type string `json:"type"` // "User" | "Group"
	ID   int64  `json:"id"`
}

func (c Creator) Key() string { return fmt.Sprintf("%s:%d", c.Type, c.ID) }

type AssetInfo struct {
	ID      int64   `json:"id"`
	Type    string  `json:"type"` // Animation, Audio, Decal, ...
	Name    string  `json:"name"`
	Creator Creator `json:"creator"`
	Source  string  `json:"source"` // which endpoint answered
}

// Asset type ids (Enum.AssetType) -> Open Cloud names.
var legacyTypeNames = map[int]string{1: "Image", 3: "Audio", 4: "Mesh", 10: "Model", 13: "Decal", 24: "Animation", 40: "MeshPart", 62: "Video"}

// GetAsset uses Open Cloud Assets API. Works for assets the key's owner can manage.
func (c *Client) GetAsset(ctx context.Context, apiKey string, id int64) (*AssetInfo, error) {
	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/assets/v1/assets/%d", c.APIs, id), nil)
	body, _, err := c.do(ctx, req, apiKey)
	if err != nil {
		return nil, err
	}
	var v struct {
		AssetID         string `json:"assetId"`
		AssetType       string `json:"assetType"`
		DisplayName     string `json:"displayName"`
		CreationContext struct {
			Creator struct {
				UserID  string `json:"userId"`
				GroupID string `json:"groupId"`
			} `json:"creator"`
		} `json:"creationContext"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, err
	}
	info := &AssetInfo{ID: id, Type: normalizeType(v.AssetType), Name: v.DisplayName, Source: "open-cloud"}
	if g := v.CreationContext.Creator.GroupID; g != "" {
		info.Creator = Creator{Type: "Group", ID: atoi(g)}
	} else {
		info.Creator = Creator{Type: "User", ID: atoi(v.CreationContext.Creator.UserID)}
	}
	return info, nil
}

// GetAssetPublic reads public catalog metadata (no auth, grants no access).
func (c *Client) GetAssetPublic(ctx context.Context, id int64) (*AssetInfo, error) {
	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/v2/assets/%d/details", c.Economy, id), nil)
	body, _, err := c.do(ctx, req, "")
	if err != nil {
		return nil, err
	}
	var v struct {
		AssetID     int64  `json:"AssetId"`
		AssetTypeID int    `json:"AssetTypeId"`
		Name        string `json:"Name"`
		Creator     struct {
			CreatorType     string `json:"CreatorType"`
			CreatorTargetID int64  `json:"CreatorTargetId"`
		} `json:"Creator"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, err
	}
	if v.AssetTypeID == 0 {
		return nil, ErrNotFound
	}
	t := legacyTypeNames[v.AssetTypeID]
	if t == "" {
		t = "Type" + strconv.Itoa(v.AssetTypeID)
	}
	return &AssetInfo{ID: id, Type: t, Name: v.Name, Source: "public",
		Creator: Creator{Type: v.Creator.CreatorType, ID: v.Creator.CreatorTargetID}}, nil
}

func normalizeType(t string) string {
	t = strings.TrimPrefix(t, "ASSET_TYPE_")
	switch strings.ToUpper(t) {
	case "ANIMATION":
		return "Animation"
	case "AUDIO":
		return "Audio"
	case "DECAL":
		return "Decal"
	case "MODEL":
		return "Model"
	case "IMAGE":
		return "Image"
	case "MESH":
		return "Mesh"
	case "VIDEO":
		return "Video"
	}
	return t
}

func atoi(s string) int64 { n, _ := strconv.ParseInt(s, 10, 64); return n }

// ---------- Download ----------

// Download fetches asset content via the official Open Cloud asset delivery
// endpoint. Roblox only returns a location if the key's owner may access it.
func (c *Client) Download(ctx context.Context, apiKey string, id int64) ([]byte, error) {
	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/asset-delivery-api/v1/assetId/%d", c.APIs, id), nil)
	body, _, err := c.do(ctx, req, apiKey)
	if err != nil {
		return nil, err
	}
	var loc struct {
		Location string `json:"location"`
		Errors   []struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &loc); err != nil {
		return nil, err
	}
	if loc.Location == "" {
		if len(loc.Errors) > 0 {
			return nil, fmt.Errorf("%w (%s)", ErrForbidden, loc.Errors[0].Message)
		}
		return nil, errors.New("asset delivery returned no location")
	}
	// The location is a short-lived signed CDN URL: no key must be sent to it.
	req2, _ := http.NewRequest("GET", loc.Location, nil)
	data, _, err := c.do(ctx, req2, "")
	if err != nil {
		return nil, fmt.Errorf("CDN download: %w", err)
	}
	if len(data) > 2 && data[0] == 0x1f && data[1] == 0x8b {
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		return io.ReadAll(io.LimitReader(zr, 64<<20))
	}
	return data, nil
}

// ---------- Upload ----------

type CreateRequest struct {
	AssetType   string
	DisplayName string
	Description string
	Creator     Creator
	ContentType string
	FileName    string
	Content     []byte
}

// Create uploads a new asset and waits for the operation to finish.
func (c *Client) Create(ctx context.Context, apiKey string, r CreateRequest) (int64, error) {
	creator := map[string]string{}
	if r.Creator.Type == "Group" {
		creator["groupId"] = strconv.FormatInt(r.Creator.ID, 10)
	} else {
		creator["userId"] = strconv.FormatInt(r.Creator.ID, 10)
	}
	meta, _ := json.Marshal(map[string]any{
		"assetType":       r.AssetType,
		"displayName":     r.DisplayName,
		"description":     r.Description,
		"creationContext": map[string]any{"creator": creator},
	})

	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	_ = w.WriteField("request", string(meta))
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="fileContent"; filename=%q`, r.FileName))
	h.Set("Content-Type", r.ContentType)
	part, _ := w.CreatePart(h)
	_, _ = part.Write(r.Content)
	_ = w.Close()

	req, _ := http.NewRequest("POST", c.APIs+"/assets/v1/assets", &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	body, _, err := c.do(ctx, req, apiKey)
	if err != nil {
		return 0, err
	}
	var op operation
	if err := json.Unmarshal(body, &op); err != nil {
		return 0, err
	}
	for i := 0; !op.Done; i++ {
		if i >= 60 {
			return 0, errors.New("upload operation timed out")
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(c.PollInterval):
		}
		id := strings.TrimPrefix(op.Path, "operations/")
		if id == "" {
			id = op.OperationID
		}
		preq, _ := http.NewRequest("GET", c.APIs+"/assets/v1/operations/"+id, nil)
		pbody, _, err := c.do(ctx, preq, apiKey)
		if err != nil {
			if errors.Is(err, ErrRateLimited) {
				var rl *RateLimitError
				errors.As(err, &rl)
				time.Sleep(rl.RetryAfter)
				continue
			}
			return 0, fmt.Errorf("polling operation: %w", err)
		}
		op = operation{}
		if err := json.Unmarshal(pbody, &op); err != nil {
			return 0, err
		}
	}
	if op.Error != nil {
		if isModerationMessage(op.Error.Message) {
			return 0, fmt.Errorf("%w (%s)", ErrModerated, op.Error.Message)
		}
		return 0, fmt.Errorf("upload failed: %s", op.Error.Message)
	}
	if op.Response == nil {
		return 0, errors.New("operation finished without an asset")
	}
	if op.Response.AssetID != "" {
		return strconv.ParseInt(op.Response.AssetID, 10, 64)
	}
	p := op.Response.Path
	if i := strings.LastIndex(p, "/"); i >= 0 && i < len(p)-1 {
		return strconv.ParseInt(p[i+1:], 10, 64)
	}
	return 0, errors.New("operation response has no asset id")
}

type operation struct {
	Path        string `json:"path"`
	OperationID string `json:"operationId"`
	Done        bool   `json:"done"`
	Error       *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Response *struct {
		AssetID string `json:"assetId"`
		Path    string `json:"path"`
	} `json:"response"`
}
