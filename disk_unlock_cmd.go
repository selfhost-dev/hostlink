package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/urfave/cli/v3"

	"hostlink/app/services/agentstate"
	"hostlink/app/services/diskunlock"
	"hostlink/config/appconf"
	"hostlink/internal/apiserver"
	"hostlink/internal/crypto"
)

func diskUnlockCommand() *cli.Command {
	return &cli.Command{
		Name:  "disk-unlock",
		Usage: "Unlock the encrypted data disk with the key the control plane sends, then mount it",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "container", Usage: "LUKS container file", Value: "/srv/selfhost-vault.img"},
			&cli.StringFlag{Name: "mapper", Usage: "device-mapper name", Value: "selfhost-data"},
			&cli.StringFlag{Name: "mount", Usage: "where the filesystem is mounted", Value: "/srv/selfhost-data"},
			&cli.DurationFlag{Name: "timeout", Usage: "give up after this long (0: keep trying)", Value: 0},
		},
		Action: runDiskUnlock,
	}
}

func runDiskUnlock(ctx context.Context, cmd *cli.Command) error {
	logger := log.New(os.Stderr, "[disk-unlock] ", log.LstdFlags)

	state := agentstate.New(appconf.AgentStatePath())
	if err := state.Load(); err != nil {
		return fmt.Errorf("loading agent state: %w", err)
	}
	agentID := state.GetAgentID()
	if agentID == "" {
		return fmt.Errorf("agent not registered: missing agent ID")
	}
	privateKey, err := crypto.LoadPrivateKey(appconf.AgentPrivateKeyPath())
	if err != nil {
		return fmt.Errorf("loading the agent key: %w", err)
	}
	client, err := apiserver.NewDefaultClient()
	if err != nil {
		return fmt.Errorf("creating the control-plane client: %w", err)
	}

	if timeout := cmd.Duration("timeout"); timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	unlocker := diskunlock.New(client, diskunlock.NewLinuxSystem(), agentID, privateKey, diskunlock.Config{
		ContainerFile: cmd.String("container"),
		MapperName:    cmd.String("mapper"),
		MountPoint:    cmd.String("mount"),
		InitialDelay:  2 * time.Second,
		MaxDelay:      time.Minute,
	}, logger)
	return unlocker.Run(ctx)
}
