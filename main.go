package main

import (
	"context"
	"fmt"
	"hostlink/app"
	"hostlink/app/jobs/heartbeatjob"
	"hostlink/app/jobs/metricsjob"
	"hostlink/app/jobs/registrationjob"
	"hostlink/app/jobs/selfupdatejob"
	"hostlink/app/jobs/taskjob"
	"hostlink/app/services/agentstate"
	"hostlink/app/services/heartbeat"
	"hostlink/app/services/localtaskstore"
	"hostlink/app/services/metrics"
	"hostlink/app/services/requestsigner"
	"hostlink/app/services/rollout"
	"hostlink/app/services/sqlstream"
	"hostlink/app/services/taskfetcher"
	"hostlink/app/services/taskrecovery"
	"hostlink/app/services/taskreporter"
	"hostlink/app/services/updatecheck"
	"hostlink/app/services/updatedownload"
	"hostlink/app/services/updatepreflight"
	"hostlink/app/services/wsclient"
	"hostlink/cmd/upgrade"
	"hostlink/config"
	"hostlink/config/appconf"
	"hostlink/internal/apiserver"
	"hostlink/internal/crypto"
	"hostlink/internal/dbconn"
	"hostlink/internal/httpclient"
	"hostlink/internal/sdnotify"
	"hostlink/internal/update"
	"hostlink/internal/validator"
	"hostlink/version"
	"log"
	"os"
	"syscall"
	"time"

	"github.com/joho/godotenv"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/urfave/cli/v3"
)

func init() {
	_ = godotenv.Load()
}

func newApp() *cli.Command {
	return &cli.Command{
		Name:    "hostlink",
		Usage:   "Hostlink agent",
		Version: version.Version,
		Action:  runServer,
		Commands: []*cli.Command{
			{
				Name:  "version",
				Usage: "Print the version",
				Action: func(ctx context.Context, cmd *cli.Command) error {
					fmt.Println(version.Version)
					return nil
				},
			},
			{
				Name:  "upgrade",
				Usage: "Upgrade the hostlink binary in-place",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:    "install-path",
						Usage:   "Target path to install the binary",
						Value:   "/usr/bin/hostlink",
						Sources: cli.EnvVars("HOSTLINK_INSTALL_PATH"),
					},
					&cli.BoolFlag{
						Name:  "dry-run",
						Usage: "Validate preconditions without performing the upgrade",
					},
					&cli.StringFlag{
						Name:   "base-dir",
						Usage:  "Override update base directory (for testing)",
						Hidden: true,
					},
					&cli.StringFlag{
						Name:   "update-id",
						Usage:  "Unique ID for this update operation",
						Hidden: true,
					},
					&cli.StringFlag{
						Name:   "source-version",
						Usage:  "Version being upgraded from",
						Hidden: true,
					},
				},
				Action: runUpgrade,
			},
			diskUnlockCommand(),
			diskLockCommand(),
		},
	}
}

const upgradeTimeout = 90 * time.Second

func runUpgrade(ctx context.Context, cmd *cli.Command) error {
	installPath := cmd.String("install-path")
	if installPath == "" {
		return fmt.Errorf("--install-path cannot be empty")
	}

	dryRun := cmd.Bool("dry-run")
	baseDir := cmd.String("base-dir")
	updateID := cmd.String("update-id")
	sourceVersion := cmd.String("source-version")

	// Resolve self path (the staged binary that was executed)
	selfPath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("cannot determine self path: %w", err)
	}

	// Set up paths (use custom base-dir if provided, otherwise defaults)
	var paths update.Paths
	if baseDir != "" {
		paths = update.NewPaths(baseDir)
	} else {
		paths = update.DefaultPaths()
	}

	// Set up logger
	logger, cleanup, err := upgrade.NewLogger(upgrade.DefaultLogPath)
	if err != nil {
		// Fall back to stderr-only logging if we can't write the log file
		fmt.Fprintf(os.Stderr, "warning: cannot open log file: %v\n", err)
		logger = nil // Upgrader will use discard logger
	} else {
		defer cleanup()
	}

	// Skip auto-download in these cases:
	// 1. --dry-run: only validates preconditions
	// 2. --base-dir set: likely a test with custom paths
	// 3. HOSTLINK_ENV=test: explicit test environment
	// 4. Running from staging: spawned by selfupdatejob (handled by IsManualInvocation)
	skipAutoDownload := dryRun || baseDir != "" || os.Getenv("HOSTLINK_ENV") == "test"

	if !skipAutoDownload && upgrade.IsManualInvocation(selfPath, installPath, paths.StagingDir) {
		fmt.Fprintf(os.Stderr, "Manual upgrade detected, checking for latest version...\n")

		// Create auto-downloader to fetch latest version
		ad, err := upgrade.NewAutoDownloader(upgrade.NewAutoDownloaderConfig{
			StagingDir: paths.StagingDir,
			Logger:     logger,
		})
		if err != nil {
			return fmt.Errorf("failed to initialize auto-downloader: %w", err)
		}

		// Check and download latest version if available
		stagedBinary, err := ad.DownloadLatestIfNeeded(ctx)
		if err != nil {
			return fmt.Errorf("failed to download latest version: %w", err)
		}

		if stagedBinary == "" {
			fmt.Fprintf(os.Stderr, "Already running the latest version (%s)\n", version.Version)
			return nil
		}

		fmt.Fprintf(os.Stderr, "Downloaded new version, executing upgrade...\n")

		// Hand off to the staged binary to complete the upgrade
		// Pass through all original args
		args := []string{"upgrade", "--install-path", installPath}
		if baseDir != "" {
			args = append(args, "--base-dir", baseDir)
		}
		if dryRun {
			args = append(args, "--dry-run")
		}

		// This replaces the current process - never returns on success
		return upgrade.ExecStagedBinary(stagedBinary, args)
	}

	// Normal upgrade flow (spawned by selfupdatejob or exec'd from auto-download)

	// Build config
	cfg := &upgrade.Config{
		InstallPath:   installPath,
		SelfPath:      selfPath,
		BackupDir:     paths.BackupDir,
		LockPath:      paths.LockFile,
		StatePath:     paths.StateFile,
		HealthURL:     "http://127.0.0.1:" + appconf.Port() + "/health",
		TargetVersion: version.Version,
		UpdateID:      updateID,
		SourceVersion: sourceVersion,
		Logger:        logger,
	}

	u, err := upgrade.NewUpgrader(cfg)
	if err != nil {
		return err
	}

	if dryRun {
		results := u.DryRun(ctx)
		allPassed := true
		for _, r := range results {
			status := "PASS"
			if !r.Passed {
				status = "FAIL"
				allPassed = false
			}
			fmt.Fprintf(os.Stderr, "[%s] %s: %s\n", status, r.Name, r.Detail)
		}
		if !allPassed {
			return fmt.Errorf("dry-run: one or more checks failed")
		}
		return nil
	}

	// Set up timeout and signal handling
	ctx, cancel := context.WithTimeout(ctx, upgradeTimeout)
	defer cancel()

	stop := upgrade.WatchSignals(cancel)
	defer stop()

	return u.Run(ctx)
}

func runServer(ctx context.Context, cmd *cli.Command) error {
	// SIGUSR1 diagnostics: dump all goroutine stacks to stderr (journald) on demand.
	stopDump := upgrade.WatchSIGUSR1(os.Stderr)
	defer stopDump()

	// sd_notify: keep the systemd watchdog alive (no-op outside systemd).
	stopWatchdog := sdnotify.StartWatchdog()
	defer stopWatchdog()

	db, err := dbconn.GetConn(
		dbconn.WithURL(appconf.DBURL()),
	)
	if err != nil {
		log.Fatal("db connection failed", err)
	}

	defer dbconn.Close()

	container := app.NewContainer(db)

	if err := container.Migrate(); err != nil {
		log.Fatal("migration failed", err)
	}

	e := echo.New()
	e.Validator = validator.New()

	e.Use(middleware.Logger())
	e.Use(middleware.Recover())

	config.AddRoutesV2(e, container)

	// Agent-related jobs run in goroutine after registration
	go func() {
		jobCtx, cancelJobs := context.WithCancel(ctx)
		defer cancelJobs()
		localStore, recovery, err := recoverLocalTaskStore(taskrecovery.NewFinder())
		if err != nil {
			log.Printf("failed to initialize local task store: %v", err)
		} else {
			defer localStore.Close()
		}

		registeredChan := make(chan bool, 1)

		registrationJob := registrationjob.NewWithConfig(&registrationjob.Config{
			FingerprintPath: appconf.AgentFingerprintPath(),
			AgentState:      agentstate.New(appconf.AgentStatePath()),
			Trigger: func(fn func() error) {
				// MaxRetries 0 = retry forever: the agent is useless until it
				// registers, and giving up would leave the process blocked on
				// registeredChan below with no heartbeat, tasks, or metrics.
				registrationjob.TriggerWithConfig(fn, registrationjob.TriggerConfig{
					MaxRetries:    0,
					InitialDelay:  appconf.RegistrationRetryInitialDelay(),
					BackoffFactor: 2,
					MaxDelay:      5 * time.Minute,
				})
			},
		})
		registrationJob.Register(registeredChan)

		// Wait for registration to complete
		<-registeredChan
		log.Println("Agent registered, starting task job...")
		deliveryCoordinator := rollout.NewCoordinator(appconf.WebSocketDeliveryEnabled(), appconf.WebSocketPollingFallbackThreshold())
		var resultChannel taskjob.ResultChannel
		taskJob := taskjob.NewJobWithConf(taskjob.TaskJobConfig{
			PollingGate:          deliveryCoordinator,
			OutputFlushInterval:  appconf.TaskOutputFlushInterval(),
			OutputFlushThreshold: appconf.TaskOutputFlushThreshold(),
			OutputDir:            appconf.TaskOutputDir(),
			Trigger: func(ctx context.Context, fn func() error) {
				taskjob.TriggerWithConfig(ctx, fn, taskjob.TriggerConfig{InitialDelay: appconf.TaskPollInterval()})
			},
		})
		// Before anything reports: the heartbeat and the hello list the adopted runs (selfhost #7778).
		taskJob.Adopt(recovery.AdoptedRuns())
		go recovery.EndRecordsAfterOldRuns(jobCtx)
		webSocketStarted := startWebSocketClientIfEnabled(jobCtx, func() (webSocketRuntime, error) {
			runtime, err := newDefaultWebSocketRuntime(localStore, taskJob, deliveryCoordinator, recovery.SnapshotGate())
			if err == nil {
				resultChannel = runtime.(taskjob.ResultChannel)
			}
			return runtime, err
		})

		fetcher, err := taskfetcher.NewDefault()
		if err != nil {
			log.Printf("failed to initialize task fetcher: %v", err)
			return
		}
		reporter, err := taskreporter.NewDefault()
		if err != nil {
			log.Printf("failed to initialize task reporter: %v", err)
			return
		}
		taskJob.Register(jobCtx, fetcher, reporter, resultChannel)

		metricsReporter, err := metrics.New()
		if err != nil {
			log.Printf("failed to initialize metrics reporter: %v", err)
			return
		}
		metricsJob := metricsjob.NewJobWithConf(metricsjob.MetricsJobConfig{
			Trigger: func(ctx context.Context, fn func() error) {
				metricsjob.TriggerWithConfig(ctx, fn, metricsjob.TriggerConfig{InitialDelay: appconf.MetricsPushInterval()})
			},
			CredFetchInterval: 2,
		})
		metricsJob.Register(jobCtx, metricsReporter, metricsReporter)

		heartbeatSvc, err := heartbeat.New(heartbeatOptions(taskJob, localStore, webSocketStarted, recovery.ReportGate())...)
		if err != nil {
			log.Printf("failed to initialize heartbeat service: %v", err)
			return
		}
		heartbeatJob := heartbeatjob.NewWithConfig(heartbeatjob.HeartbeatJobConfig{
			Trigger: func(ctx context.Context, fn func() error) {
				heartbeatjob.TriggerWithConfig(ctx, fn, heartbeatjob.TriggerConfig{Interval: appconf.HeartbeatInterval()})
			},
		})
		heartbeatJob.Register(jobCtx, heartbeatSvc, taskJob)

		// Self-update job (gated by config)
		if appconf.SelfUpdateEnabled() {
			startSelfUpdateJob(jobCtx)
		}

		// The SQL stream path's query service (gated by config; the backend decides per agent)
		if appconf.SQLStreamEnabled() {
			startSQLStream(jobCtx)
		}

		<-jobCtx.Done()
	}()

	sdnotify.NotifyReady()
	return e.Start(fmt.Sprintf(":%s", appconf.Port()))
}

type webSocketRuntime interface {
	Start(context.Context) error
}

func startWebSocketClientIfEnabled(ctx context.Context, constructor func() (webSocketRuntime, error)) bool {
	if !appconf.WebSocketEnabled() {
		return false
	}
	runtime, err := constructor()
	if err != nil {
		log.Printf("failed to initialize websocket client: %v", err)
		return false
	}
	go func() {
		if err := runtime.Start(ctx); err != nil {
			log.Printf("websocket client stopped with error: %v", err)
		}
	}()
	return true
}

// heartbeatOptions makes the heartbeat report the attempts the task runner holds and, only when
// the WebSocket client started, the attempts whose final waits in the outbox: nothing else
// delivers those finals, so without the client they would be renewed forever (selfhost #7740).
func heartbeatOptions(runner heartbeat.RunningTaskLister, store *localtaskstore.Store, webSocketStarted bool, reportGate func() string) []heartbeat.Option {
	opts := []heartbeat.Option{heartbeat.WithRunningTasks(runner), heartbeat.WithReportGate(reportGate)}
	if store != nil && webSocketStarted {
		opts = append(opts, heartbeat.WithUnackedFinals(store))
	}
	return opts
}

// The heartbeat and the hello report the attempts the task runner holds (the heartbeat adds those
// with an unacknowledged final), and the WebSocket client ends the local record of a run the
// runner recovered from a panic (selfhost #7740). The runner records a start before it launches
// the script and releases a delivered attempt's claim when its run ends (selfhost #7814).
var (
	_ wsclient.RunningTaskLister    = (*taskjob.TaskJob)(nil)
	_ heartbeat.RunningTaskLister   = (*taskjob.TaskJob)(nil)
	_ heartbeat.UnackedFinalLister  = (*localtaskstore.Store)(nil)
	_ taskjob.AbandonedRunFinalizer = (*wsclient.Client)(nil)
	_ taskjob.StartRecorder         = (*wsclient.Client)(nil)
	_ taskjob.QueuedRunReleaser     = (*wsclient.Client)(nil)
	_ wsclient.TaskEnqueuer         = (*taskjob.TaskJob)(nil)
)

func newDefaultWebSocketRuntime(localStore *localtaskstore.Store, taskJob *taskjob.TaskJob, deliveryCoordinator wsclient.DeliveryCoordinator, snapshotGate func() string) (webSocketRuntime, error) {
	state := agentstate.New(appconf.AgentStatePath())
	if err := state.Load(); err != nil {
		return nil, fmt.Errorf("failed to load agent state: %w", err)
	}
	if localStore == nil {
		return nil, fmt.Errorf("local task store is not available")
	}
	return wsclient.New(wsclient.Config{
		URL:                 appconf.WebSocketURL(),
		AgentState:          state,
		PrivateKeyPath:      appconf.AgentPrivateKeyPath(),
		ReconnectMin:        appconf.WebSocketReconnectMin(),
		ReconnectMax:        appconf.WebSocketReconnectMax(),
		PingInterval:        appconf.WebSocketPingInterval(),
		ResultOutbox:        localStore,
		ReceiptStore:        localStore,
		RecoveryStore:       localStore,
		TaskEnqueuer:        taskJob,
		RunningTasks:        taskJob,
		TaskSnapshotGate:    snapshotGate,
		ResultsEnabled:      appconf.WebSocketResultsEnabled(),
		DeliveryEnabled:     appconf.WebSocketDeliveryEnabled(),
		DeliveryCoordinator: deliveryCoordinator,
	})
}

// recoverLocalTaskStore opens the local task store and runs startup recovery: the runs the
// previous agent process left alive are adopted (never killed) before any running record is
// ended as interrupted (selfhost #7778).
func recoverLocalTaskStore(finder *taskrecovery.Finder) (*localtaskstore.Store, taskrecovery.Result, error) {
	store, err := localtaskstore.NewDefault()
	if err != nil {
		recovery, _ := taskrecovery.Recover(nil, finder, taskrecovery.Options{OutputDir: appconf.TaskOutputDir()})
		return nil, recovery, err
	}

	if snap, err := store.Snapshot(); err != nil {
		log.Printf("failed to load task store snapshot: %v", err)
	} else {
		logStaleLoopState(snap, log.Printf)
	}

	recovery, err := taskrecovery.Recover(store, finder, taskrecovery.Options{OutputDir: appconf.TaskOutputDir()})
	if err != nil {
		_ = store.Close()
		return nil, recovery, err
	}
	return store, recovery, nil
}

// logStaleLoopState reports persisted loop state recovered at startup
// (in-flight task, received-not-started attempts, unacked outbox messages).
// The last metric push time is not persisted anywhere, so it cannot be reported.
func logStaleLoopState(snap localtaskstore.Snapshot, logf func(format string, args ...any)) {
	inFlight := 0
	if snap.RunningTask != nil {
		inFlight = 1
	}
	logf("startup: recovered stale loop state: %d in-flight task(s), %d received-not-started, %d unacked final(s), %d unacked output range(s)",
		inFlight, len(snap.ReceivedNotStarted), len(snap.UnackedFinals), len(snap.UnackedOutput))
}

// startSQLStream runs the SQL stream path's query service (app/services/sqlstream) beside the
// task runner, once the agent is registered.
func startSQLStream(ctx context.Context) {
	state := agentstate.New(appconf.AgentStatePath())
	if err := state.Load(); err != nil {
		log.Printf("sql stream: agent state not loaded: %v", err)
		return
	}
	agentID := state.GetAgentID()
	if agentID == "" {
		log.Printf("sql stream: agent ID not available, skipping")
		return
	}
	key, err := crypto.LoadPrivateKey(appconf.AgentPrivateKeyPath())
	if err != nil {
		log.Printf("sql stream: agent key not loaded: %v", err)
		return
	}
	client, err := apiserver.NewDefaultClient()
	if err != nil {
		log.Printf("sql stream: control plane client: %v", err)
		return
	}
	httpclient.AddCapability(sqlstream.Capability)
	svc := sqlstream.New(sqlstream.Config{
		AgentID:       agentID,
		PrivateKey:    key,
		API:           sqlstream.NewBackendAPI(client, agentID, key),
		ClickHouseURL: appconf.SQLStreamClickHouseURL(),
		UsersDir:      appconf.SQLStreamUsersDir(),
	})
	go svc.Run(ctx)
}

func startSelfUpdateJob(ctx context.Context) {
	paths := update.DefaultPaths()

	// Ensure update directories exist with correct permissions
	if err := update.InitDirectories(paths.BaseDir); err != nil {
		log.Printf("failed to initialize update directories: %v", err)
		return
	}

	// Clean staging dir on boot and ensure it's ready for use
	stagingMgr := updatedownload.NewStagingManager(paths.StagingDir, nil)
	if err := stagingMgr.Cleanup(); err != nil {
		log.Printf("failed to clean staging dir on boot: %v", err)
	}
	if err := stagingMgr.Prepare(); err != nil {
		log.Printf("failed to prepare staging dir: %v", err)
		return
	}

	// Load agent state for ID and signer
	state := agentstate.New(appconf.AgentStatePath())
	if err := state.Load(); err != nil {
		log.Printf("failed to load agent state for self-update: %v", err)
		return
	}
	agentID := state.GetAgentID()
	if agentID == "" {
		log.Printf("self-update: agent ID not available, skipping")
		return
	}

	// Create request signer
	signer, err := requestsigner.New(appconf.AgentPrivateKeyPath(), agentID)
	if err != nil {
		log.Printf("failed to create request signer for self-update: %v", err)
		return
	}

	// Create update checker
	checker, err := updatecheck.New(
		httpclient.NewClient(30*time.Second),
		appconf.ControlPlaneURL(),
		agentID,
		signer,
	)
	if err != nil {
		log.Printf("failed to create update checker: %v", err)
		return
	}

	// Create downloader
	downloader := updatedownload.NewDownloader(updatedownload.DefaultDownloadConfig())

	// Create preflight checker
	preflight := updatepreflight.New(updatepreflight.PreflightConfig{
		AgentBinaryPath: appconf.InstallPath(),
		UpdatesDir:      paths.BaseDir,
		StatFunc: func(path string) (uint64, error) {
			var stat syscall.Statfs_t
			if err := syscall.Statfs(path, &stat); err != nil {
				return 0, err
			}
			return stat.Bavail * uint64(stat.Bsize), nil
		},
	})

	// Create lock manager
	lockMgr := update.NewLockManager(update.LockConfig{
		LockPath: paths.LockFile,
	})

	// Create state writer
	stateWriter := update.NewStateWriter(update.StateConfig{
		StatePath: paths.StateFile,
	})

	// Configure trigger with update check interval
	triggerCfg := selfupdatejob.TriggerConfig{
		Interval: appconf.UpdateCheckInterval(),
	}

	job := selfupdatejob.NewWithConfig(selfupdatejob.SelfUpdateJobConfig{
		Trigger: func(ctx context.Context, fn func() error) {
			selfupdatejob.TriggerWithConfig(ctx, fn, triggerCfg)
		},
		UpdateChecker:    checker,
		Downloader:       downloader,
		PreflightChecker: preflight,
		LockManager:      lockMgr,
		StateWriter:      stateWriter,
		Spawn:            update.SpawnUpgrade,
		InstallBinary:    update.InstallBinary,
		CurrentVersion:   version.Version,
		InstallPath:      appconf.InstallPath(),
		StagingDir:       paths.StagingDir,
	})

	job.Register(ctx)
	log.Printf("self-update job started (interval: %s)", appconf.UpdateCheckInterval())
}

func main() {
	app := newApp()
	if err := app.Run(context.Background(), os.Args); err != nil {
		log.Fatal(err)
	}
}
