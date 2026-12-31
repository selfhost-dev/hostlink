package apiserver

import (
	"context"
	"fmt"
	"time"

	"hostlink/internal/httpclient"
)

type DiskKeyRequest struct {
	Nonce string `json:"nonce"`
}

type DiskKeyResponse struct {
	Sealed string `json:"sealed"`
}

type DiskUnlockReport struct {
	Status string `json:"status"`
	Reason string `json:"reason"`
}

type DiskKeyOperations interface {
	DiskKey(ctx context.Context, agentID string, req DiskKeyRequest) (*DiskKeyResponse, error)
	ReportDiskUnlock(ctx context.Context, agentID string, report DiskUnlockReport) error
}

func (c *client) DiskKey(ctx context.Context, agentID string, req DiskKeyRequest) (*DiskKeyResponse, error) {
	var result DiskKeyResponse
	if err := c.Post(ctx, fmt.Sprintf("/api/v1/agents/%s/disk_key", agentID), req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *client) ReportDiskUnlock(ctx context.Context, agentID string, report DiskUnlockReport) error {
	return c.Post(ctx, fmt.Sprintf("/api/v1/agents/%s/disk_unlock", agentID), report, nil)
}

func NewDiskUnlockClient() (*client, error) {
	c, err := newControlPlaneClient(30 * time.Second)
	if err != nil {
		return nil, err
	}
	c.httpClient = httpclient.NewIPv4ControlPlaneClient(30 * time.Second)
	return c, nil
}
