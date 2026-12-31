package diskunlock

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"time"

	"hostlink/internal/apiserver"
	hlcrypto "hostlink/internal/crypto"
)

const (
	BindingPrefix  = "disk-unlock:"
	StatusUnlocked = "unlocked"
	StatusFailed   = "failed"
)

type System interface {
	Mounted(mountPoint string) (bool, error)
	ContainerExists(file string) bool
	MapperOpen(name string) bool
	AttachLoop(file string) (string, error)
	OpenLUKS(device, name string, key []byte) error
	Mount(device, mountPoint string) error
}

type Config struct {
	ContainerFile string
	MapperName    string
	MountPoint    string
	InitialDelay  time.Duration
	MaxDelay      time.Duration
}

type Unlocker struct {
	keys       apiserver.DiskKeyOperations
	system     System
	agentID    string
	privateKey *rsa.PrivateKey
	cfg        Config
	logger     *log.Logger
	sleep      func(context.Context, time.Duration) error
}

func New(keys apiserver.DiskKeyOperations, system System, agentID string, privateKey *rsa.PrivateKey, cfg Config, logger *log.Logger) *Unlocker {
	return &Unlocker{keys: keys, system: system, agentID: agentID, privateKey: privateKey, cfg: cfg, logger: logger, sleep: sleepContext}
}

func (u *Unlocker) Run(ctx context.Context) error {
	mounted, err := u.system.Mounted(u.cfg.MountPoint)
	if err != nil {
		return fmt.Errorf("checking %s: %w", u.cfg.MountPoint, err)
	}
	if mounted {
		u.report(ctx, StatusUnlocked, "already_mounted")
		return nil
	}
	if !u.system.ContainerExists(u.cfg.ContainerFile) {
		return fmt.Errorf("no encrypted container at %s", u.cfg.ContainerFile)
	}

	mapperDevice := "/dev/mapper/" + u.cfg.MapperName
	if !u.system.MapperOpen(u.cfg.MapperName) {
		if err := u.openWithKey(ctx); err != nil {
			return err
		}
	}
	if err := u.system.Mount(mapperDevice, u.cfg.MountPoint); err != nil {
		u.report(ctx, StatusFailed, "mount_failed")
		return fmt.Errorf("mounting %s: %w", mapperDevice, err)
	}
	u.logger.Printf("disk unlocked and mounted at %s", u.cfg.MountPoint)
	u.report(ctx, StatusUnlocked, "opened")
	return nil
}

func (u *Unlocker) openWithKey(ctx context.Context) error {
	delay := u.cfg.InitialDelay
	var device string
	for {
		key, reason, err := u.fetchKey(ctx)
		if err != nil {
			u.logger.Printf("disk unlock: %s: %v; asking again in %s", reason, err, delay)
		} else {
			if device == "" {
				if device, err = u.system.AttachLoop(u.cfg.ContainerFile); err != nil {
					wipe(key)
					return fmt.Errorf("attaching %s: %w", u.cfg.ContainerFile, err)
				}
			}
			err = u.system.OpenLUKS(device, u.cfg.MapperName, key)
			wipe(key)
			if err == nil {
				return nil
			}
			u.logger.Printf("disk unlock: cryptsetup could not open %s: %v; asking again in %s", device, err, delay)
			u.report(ctx, StatusFailed, "open_failed")
		}
		if err := u.sleep(ctx, delay); err != nil {
			return err
		}
		delay *= 2
		if delay > u.cfg.MaxDelay {
			delay = u.cfg.MaxDelay
		}
	}
}

func (u *Unlocker) fetchKey(ctx context.Context) ([]byte, string, error) {
	nonce, err := newNonce()
	if err != nil {
		return nil, "nonce_failed", err
	}
	resp, err := u.keys.DiskKey(ctx, u.agentID, apiserver.DiskKeyRequest{Nonce: nonce})
	if err != nil {
		var apiErr *apiserver.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 {
			return nil, "refused by the control plane", err
		}
		return nil, "control plane unreachable", err
	}
	env, err := hlcrypto.OpenSealedEnv(resp.Sealed, BindingPrefix+nonce, u.privateKey)
	if err != nil {
		u.report(ctx, StatusFailed, "sealed_key_unreadable")
		return nil, "sealed_key_unreadable", err
	}
	key, err := base64.StdEncoding.DecodeString(env["DISK_KEY"])
	delete(env, "DISK_KEY")
	if err != nil || len(key) == 0 {
		u.report(ctx, StatusFailed, "sealed_key_unreadable")
		return nil, "sealed_key_unreadable", errors.New("the sealed answer holds no disk key")
	}
	return key, "", nil
}

func (u *Unlocker) report(ctx context.Context, status, reason string) {
	if err := u.keys.ReportDiskUnlock(ctx, u.agentID, apiserver.DiskUnlockReport{Status: status, Reason: reason}); err != nil {
		u.logger.Printf("disk unlock: could not report %s (%s): %v", status, reason, err)
	}
}

func newNonce() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func wipe(key []byte) {
	for i := range key {
		key[i] = 0
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
