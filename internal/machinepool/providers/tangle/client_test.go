package tangle

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/stretchr/testify/require"
)

func TestTangleRESTClientSandboxLifecycle(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-tan-test" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes":
			if r.Header.Get("Idempotency-Key") != "omnara-mch-test" {
				t.Errorf("idempotency key = %q", r.Header.Get("Idempotency-Key"))
			}
			var body createRequest
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode body: %v", err)
				return
			}
			if body.Agent || body.OwnerContext != "isolated" || body.Resources.DiskGB != 20 {
				t.Errorf("create body = %+v", body)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"sbx1","status":"running","metadata":{"omnara-machine":"mch_1"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/sbx1":
			_, _ = w.Write([]byte(`{"id":"sbx1","status":"running"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/missing":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"NOT_FOUND"}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/sandboxes/sbx1":
			_, _ = w.Write([]byte(`{"outcome":"destroyed"}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/sandboxes/missing":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"NOT_FOUND"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/sbx1/runtime/process":
			_, _ = w.Write([]byte(`{"success":true,"data":[{"pid":7,"command":"/bin/sh","running":true}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes/sbx1/runtime/process/spawn":
			var body spawnRequest
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode spawn: %v", err)
				return
			}
			if body.Executable != "/bin/sh" || body.Blocking {
				t.Errorf("spawn body = %+v", body)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"success":true,"data":{"pid":8}}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	client := newRESTClient(server.URL, "sk-tan-test", server.Client())

	created, err := client.Create(t.Context(), createRequest{
		Agent:          false,
		OwnerContext:   "isolated",
		IdempotencyKey: "omnara-mch-test",
		Resources:      sandboxResources{CPUCores: 2, MemoryMB: 4096, DiskGB: 20},
	})
	require.NoError(t, err)
	require.Equal(t, "sbx1", created.ID)
	require.Equal(t, statusRunning, created.Status)
	current, found, err := client.Get(t.Context(), "sbx1")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "sbx1", current.ID)
	_, found, err = client.Get(t.Context(), "missing")
	require.NoError(t, err)
	require.False(t, found)
	processes, err := client.ListProcesses(t.Context(), "sbx1")
	require.NoError(t, err)
	require.Equal(t, []process{{PID: 7, Command: "/bin/sh", Running: true}}, processes)
	require.NoError(t, client.SpawnProcess(t.Context(), "sbx1", spawnRequest{
		Executable: "/bin/sh",
		Args:       []string{"-c", "true"},
	}))
	require.NoError(t, client.Delete(t.Context(), "sbx1"))
	require.NoError(t, client.Delete(t.Context(), "missing"))
}

func TestTangleRESTClientListsAllPages(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("offset") {
		case "0":
			_, _ = w.Write([]byte(`{"sandboxes":[{"id":"a","status":"running"}],"listingComplete":false}`))
		case "1":
			_, _ = w.Write([]byte(`{"sandboxes":[{"id":"b","status":"stopped"}],"listingComplete":true}`))
		default:
			t.Errorf("unexpected offset %s", r.URL.Query().Get("offset"))
		}
	}))
	defer server.Close()

	sandboxes, err := newRESTClient(server.URL, "sk-tan-test", server.Client()).List(t.Context())
	require.NoError(t, err)
	require.Equal(t, []sandbox{{ID: "a", Status: "running", Metadata: map[string]string{}},
		{ID: "b", Status: "stopped", Metadata: map[string]string{}}}, sandboxes)
}

func TestTangleRESTClientDoesNotExposeErrorResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"code":"RATE_LIMIT_EXCEEDED","error":"OMNARA_MACHINE_TOKEN=secret-token"}`))
	}))
	defer server.Close()

	_, _, err := newRESTClient(server.URL, "sk-tan-test", server.Client()).Get(t.Context(), "sbx1")
	require.EqualError(t, err, "tangle API returned HTTP 429 (RATE_LIMIT_EXCEEDED)")
	delay, ok := providers.RetryAfter(err)
	require.True(t, ok)
	require.Equal(t, 7*time.Second, delay)
	require.False(t, rejectedBeforeCreate(err))
}
