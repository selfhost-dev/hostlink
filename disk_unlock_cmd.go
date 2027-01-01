package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/urfave/cli/v3"

	"hostlink/app/services/agentstate"
	"hostlink/app/services/diskunlock"
	"hostlink/config/appconf"
	"hostlink/internal/apiserver"
	hlcrypto "hostlink/internal/crypto"
)

func diskPathFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{Name: "container", Usage: "LUKS container file", Value: "/srv/selfhost-vault.img"},
		&cli.StringFlag{Name: "mapper", Usage: "device-mapper name", Value: "selfhost-data"},
		&cli.StringFlag{Name: "mount", Usage: "where the filesystem is mounted", Value: "/srv/selfhost-data"},
	}
}

func diskUnlockCommand() *cli.Command {
	return &cli.Command{
		Name:  "disk-unlock",
		Usage: "Unlock the encrypted data disk with the key the control plane sends, then mount it",
		Flags: append(diskPathFlags(),
			&cli.DurationFlag{Name: "timeout", Usage: "give up after this long (0: keep trying)", Value: 0}),
		Action: runDiskUnlock,
	}
}

func diskLockCommand() *cli.Command {
	return &cli.Command{
		Name:   "disk-lock",
		Usage:  "Unmount the encrypted data disk and close its container",
		Flags:  diskPathFlags(),
		Action: runDiskLock,
	}
}

func diskConfig(cmd *cli.Command) diskunlock.Config {
	return diskunlock.Config{
		ContainerFile: cmd.String("container"),
		MapperName:    cmd.String("mapper"),
		MountPoint:    cmd.String("mount"),
		InitialDelay:  2 * time.Second,
		MaxDelay:      time.Minute,
	}
}

func runDiskUnlock(ctx context.Context, cmd *cli.Command) error {
	logger := log.New(os.Stderr, "[disk-unlock] ", log.LstdFlags)

	if timeout := cmd.Duration("timeout"); timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	agentID, err := waitForAgentID(ctx, logger)
	if err != nil {
		return err
	}
	privateKey, err := hlcrypto.LoadPrivateKey(appconf.AgentPrivateKeyPath())
	if err != nil {
		return fmt.Errorf("loading the agent key: %w", err)
	}
	client, err := apiserver.NewDiskUnlockClient()
	if err != nil {
		return fmt.Errorf("creating the control-plane client: %w", err)
	}

	return diskunlock.New(client, diskunlock.NewLinuxSystem(), agentID, privateKey, diskConfig(cmd), logger).Run(ctx)
}

func runDiskLock(_ context.Context, cmd *cli.Command) error {
	return diskunlock.Lock(diskunlock.NewLinuxSystem(), diskConfig(cmd))
}

func waitForAgentID(ctx context.Context, logger *log.Logger) (string, error) {
	logged := false
	for {
		state := agentstate.New(appconf.AgentStatePath())
		if err := state.Load(); err == nil {
			if id := state.GetAgentID(); id != "" {
				return id, nil
			}
		}
		if !logged {
			logger.Print("agent not registered yet; waiting for it before asking for the disk key")
			logged = true
		}
		select {
		case <-ctx.Done():
			return "", errors.Join(errors.New("agent not registered"), ctx.Err())
		case <-time.After(5 * time.Second):
		}
	}
}
