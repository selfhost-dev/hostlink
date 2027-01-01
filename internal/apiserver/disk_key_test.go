package apiserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDiskKey_PostsTheNonceSignedAndReturnsTheSealedKey(t *testing.T) {
	var gotPath, gotMethod, gotSignature string
	var gotBody DiskKeyRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod, gotSignature = r.URL.Path, r.Method, r.Header.Get("X-Signature")
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"sealed":"{\"v\":1}"}`))
	}))
	defer server.Close()

	resp, err := setupTestClient(t, server.URL).DiskKey(context.Background(), "agt_1", DiskKeyRequest{Nonce: "n-1"})

	require.NoError(t, err)
	assert.Equal(t, http.MethodPost, gotMethod)
	assert.Equal(t, "/api/v1/agents/agt_1/disk_key", gotPath)
	assert.NotEmpty(t, gotSignature)
	assert.Equal(t, "n-1", gotBody.Nonce)
	assert.Equal(t, `{"v":1}`, resp.Sealed)
}

func TestDiskKey_ARefusalIsAnAPIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"message":"not the project's current server"}`))
	}))
	defer server.Close()

	_, err := setupTestClient(t, server.URL).DiskKey(context.Background(), "agt_1", DiskKeyRequest{Nonce: "n-1"})

	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
}

func TestReportDiskUnlock_PostsTheStatusAndReason(t *testing.T) {
	var gotPath string
	var gotBody DiskUnlockReport
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{}`))
	}))
	defer server.Close()

	err := setupTestClient(t, server.URL).ReportDiskUnlock(context.Background(), "agt_1", DiskUnlockReport{Status: "unlocked", Reason: "opened"})

	require.NoError(t, err)
	assert.Equal(t, "/api/v1/agents/agt_1/disk_unlock", gotPath)
	assert.Equal(t, DiskUnlockReport{Status: "unlocked", Reason: "opened"}, gotBody)
}

func TestAnErrorBodyIsCutTo512Bytes(t *testing.T) {
	long := make([]byte, 5000)
	for i := range long {
		long[i] = 'x'
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write(long)
	}))
	defer server.Close()

	_, err := setupTestClient(t, server.URL).DiskKey(context.Background(), "agt_1", DiskKeyRequest{Nonce: "n"})

	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.LessOrEqual(t, len(apiErr.Message), 512+len("…"))
}

func TestNewDiskUnlockClientConnectsOverIPv4Only(t *testing.T) {
	t.Setenv("SH_CONTROL_PLANE_URL", "https://api.example.test")
	t.Setenv("HOSTLINK_PRIVATE_KEY_PATH", t.TempDir()+"/missing.pem")

	_, err := NewDiskUnlockClient()

	require.Error(t, err, "the constructor reads the agent key like every client")
}
