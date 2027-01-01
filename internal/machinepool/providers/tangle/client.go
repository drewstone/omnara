package tangle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/outboundhttp"
)

const (
	apiBaseURL   = "https://sandbox.tangle.tools"
	listPageSize = 100
)

const (
	statusPending      = "pending"
	statusProvisioning = "provisioning"
	statusRunning      = "running"
	statusStopped      = "stopped"
	statusFailed       = "failed"
	statusExpired      = "expired"
	statusDeleted      = "deleted"
)

const (
	lifecycleSuspending = "suspending"
	lifecycleSuspended  = "suspended"
	lifecycleDeleting   = "deleting"
	lifecycleMoving     = "moving"
)

var lifecycleHTTPClient = outboundhttp.NewPublicClient(outboundhttp.PublicClientOptions{
	DisableResponseHeaderTimeout: true,
	Timeout:                      provisioningTimeout,
})

type sandbox struct {
	ID             string
	Name           string
	Status         string
	LifecycleState string
	Metadata       map[string]string
}

type process struct {
	PID     int    `json:"pid"`
	Command string `json:"command"`
	Running bool   `json:"running"`
}

type apiClient interface {
	Create(context.Context, createRequest) (sandbox, error)
	List(context.Context) ([]sandbox, error)
	Get(context.Context, string) (sandbox, bool, error)
	Delete(context.Context, string) error
	ListProcesses(context.Context, string) ([]process, error)
	SpawnProcess(context.Context, string, spawnRequest) error
	CheckConnection(context.Context) error
}

type createRequest struct {
	Name           string            `json:"name"`
	Agent          bool              `json:"agent"`
	OwnerContext   string            `json:"ownerContext"`
	Environment    string            `json:"environment,omitempty"`
	Env            map[string]string `json:"env"`
	Metadata       map[string]string `json:"metadata"`
	Resources      sandboxResources  `json:"resources"`
	IdempotencyKey string            `json:"idempotencyKey"`
}

type sandboxResources struct {
	CPUCores int `json:"cpuCores"`
	MemoryMB int `json:"memoryMB"`
	DiskGB   int `json:"diskGB"`
}

type spawnRequest struct {
	Executable string            `json:"executable"`
	Args       []string          `json:"args"`
	Env        map[string]string `json:"env"`
	Blocking   bool              `json:"blocking"`
}

type sandboxPayload struct {
	ID             string         `json:"id"`
	Name           string         `json:"name"`
	Status         string         `json:"status"`
	LifecycleState string         `json:"lifecycleState"`
	Metadata       map[string]any `json:"metadata"`
}

type restClient struct {
	baseURL    string
	apiToken   string
	httpClient *http.Client
}

func newRESTClient(baseURL, token string, httpClient *http.Client) *restClient {
	return &restClient{
		baseURL:    strings.TrimRight(baseURL, "/"),
		apiToken:   token,
		httpClient: httpClient,
	}
}

func (c *restClient) Create(ctx context.Context, request createRequest) (sandbox, error) {
	var payload sandboxPayload
	headers := c.authHeaders()
	headers["Idempotency-Key"] = request.IdempotencyKey
	if err := c.call(ctx, http.MethodPost, "/v1/sandboxes", headers, request, &payload); err != nil {
		return sandbox{}, err
	}
	return payload.sandbox(), nil
}

func (c *restClient) Get(ctx context.Context, id string) (sandbox, bool, error) {
	var payload sandboxPayload
	err := c.call(ctx, http.MethodGet, "/v1/sandboxes/"+url.PathEscape(id), c.authHeaders(), nil, &payload)
	if isNotFound(err) {
		return sandbox{}, false, nil
	}
	if err != nil {
		return sandbox{}, false, err
	}
	return payload.sandbox(), true, nil
}

func (c *restClient) List(ctx context.Context) ([]sandbox, error) {
	var sandboxes []sandbox
	offset := 0
	for {
		query := url.Values{}
		query.Set("limit", strconv.Itoa(listPageSize))
		query.Set("offset", strconv.Itoa(offset))
		var response struct {
			Sandboxes       []sandboxPayload `json:"sandboxes"`
			ListingComplete bool             `json:"listingComplete"`
		}
		if err := c.call(
			ctx,
			http.MethodGet,
			"/v1/sandboxes?"+query.Encode(),
			c.authHeaders(),
			nil,
			&response,
		); err != nil {
			return nil, err
		}
		for _, item := range response.Sandboxes {
			sandboxes = append(sandboxes, item.sandbox())
		}
		if response.ListingComplete || len(response.Sandboxes) == 0 {
			return sandboxes, nil
		}
		offset += len(response.Sandboxes)
		if offset > 10_000 {
			return nil, errors.New("tangle sandbox list exceeded the page limit")
		}
	}
}

func (c *restClient) Delete(ctx context.Context, id string) error {
	err := c.call(
		ctx,
		http.MethodDelete,
		"/v1/sandboxes/"+url.PathEscape(id),
		c.authHeaders(),
		nil,
		nil,
	)
	if isNotFound(err) {
		return nil
	}
	return err
}

func (c *restClient) ListProcesses(ctx context.Context, id string) ([]process, error) {
	var response struct {
		Data []process `json:"data"`
	}
	err := c.call(
		ctx,
		http.MethodGet,
		"/v1/sandboxes/"+url.PathEscape(id)+"/runtime/process",
		c.authHeaders(),
		nil,
		&response,
	)
	if err != nil {
		return nil, err
	}
	return response.Data, nil
}

func (c *restClient) SpawnProcess(ctx context.Context, id string, request spawnRequest) error {
	return c.call(
		ctx,
		http.MethodPost,
		"/v1/sandboxes/"+url.PathEscape(id)+"/runtime/process/spawn",
		c.authHeaders(),
		request,
		nil,
	)
}

func (c *restClient) CheckConnection(ctx context.Context) error {
	return c.call(ctx, http.MethodGet, "/v1/sandboxes?limit=1", c.authHeaders(), nil, nil)
}

func (c *restClient) authHeaders() map[string]string {
	return map[string]string{"Authorization": "Bearer " + c.apiToken}
}

func (c *restClient) call(
	ctx context.Context,
	method, path string,
	headers map[string]string,
	body, out any,
) error {
	response, err := providers.DoHTTPResponse(
		ctx,
		c.httpClient,
		providers.Tangle,
		method,
		c.baseURL+path,
		headers,
		body,
	)
	if err != nil {
		return err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return providers.WithResponse(apiError{
			StatusCode: response.StatusCode,
			Code:       errorCode(response.Body),
		}, response)
	}
	if out == nil || len(response.Body) == 0 {
		return nil
	}
	if err := json.Unmarshal(response.Body, out); err != nil {
		return fmt.Errorf("decode tangle response: %w", err)
	}
	return nil
}

func (p sandboxPayload) sandbox() sandbox {
	metadata := make(map[string]string, len(p.Metadata))
	for key, value := range p.Metadata {
		if text, ok := value.(string); ok {
			metadata[key] = text
		}
	}
	return sandbox{
		ID:             p.ID,
		Name:           p.Name,
		Status:         p.Status,
		LifecycleState: p.LifecycleState,
		Metadata:       metadata,
	}
}

func errorCode(body []byte) string {
	var payload struct {
		Code  string `json:"code"`
		Error any    `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}
	if payload.Code != "" {
		return payload.Code
	}
	nested, ok := payload.Error.(map[string]any)
	if !ok {
		return ""
	}
	code, _ := nested["code"].(string)
	return code
}

type apiError struct {
	StatusCode int
	Code       string
}

func (e apiError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("tangle API returned HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("tangle API returned HTTP %d (%s)", e.StatusCode, e.Code)
}

func isNotFound(err error) bool {
	var apiErr apiError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

func isTooManyRequests(err error) bool {
	var apiErr apiError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusTooManyRequests
}

func rejectedBeforeCreate(err error) bool {
	var apiErr apiError
	return errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 &&
		apiErr.StatusCode != http.StatusRequestTimeout && apiErr.StatusCode != http.StatusTooManyRequests
}
