package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/csmith/envflag/v2"
	"github.com/csmith/slogflags"
	"github.com/docker/docker/client"
)

const (
	labelPreBackupCmd  = "com.greboid.bailer.pre-backup-cmd"
	labelPostBackupCmd = "com.greboid.bailer.post-backup-cmd"
	labelExecUser      = "com.greboid.bailer.exec-user"
	labelExclude       = "com.greboid.bailer.exclude"
	labelInclude       = "com.greboid.bailer.include"

	labelHelperImage   = "com.greboid.bailer.helper-image"
	labelHelperPreCmd  = "com.greboid.bailer.helper-pre-cmd"
	labelHelperPostCmd = "com.greboid.bailer.helper-post-cmd"
)

var (
	backupDir    = flag.String("backup-dir", "/backups", "Directory to backups")
	mode         = flag.String("mode", "exclude", "Filtering mode: exclude or include")
	once         = flag.Bool("once", false, "Run a single backup and exit")
	dryRun       = flag.Bool("dry-run", false, "Show what would be backed up without performing any actions")
	daemon       = flag.Duration("daemon", 0, "Run as a daemon, performing backups intervals")
	backend      = flag.String("backend", "local", "Backup backend: local or restic")
	resticBin    = flag.String("restic-bin", "restic", "Path to the restic binary")
	resticHost   = flag.String("restic-host", "", "Host identity used for restic snapshots (defaults to the Docker daemon's hostname)")
	resticMode   = flag.String("restic-mode", "tar", "Restic snapshot layout: tar (streamed archive per volume) or files (individual files, staged under the backup directory)")
	heartbeatURL = flag.String("heartbeat-url", "", "URL to POST Prometheus-format backup coverage and last success metrics to")
)

func main() {
	// The export-volume subcommand is an internal entry point used by the
	// restic backend: it must run before global flag parsing.
	if len(os.Args) > 1 && os.Args[1] == "export-volume" {
		os.Exit(runExportCommand(os.Args[2:]))
	}

	envflag.Parse()
	_ = slogflags.Logger(slogflags.WithSetDefault(true))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if *mode != "exclude" && *mode != "include" {
		slog.Error("Invalid mode, must be 'exclude' or 'include'", "mode", *mode)
		os.Exit(1)
	}

	if err := validateBackend(*backend, *resticBin, *resticMode, *backupDir, exec.LookPath); err != nil {
		slog.Error("Invalid backend configuration", "error", err)
		os.Exit(1)
	}

	rawCli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		slog.Error("Failed to create Docker client", "error", err)
		os.Exit(1)
	}
	defer rawCli.Close()

	cli := dockerClient{rawCli}

	backendImpl, err := newBackend(ctx, *backend, cli, *backupDir, *resticBin, *resticHost, *resticMode)
	if err != nil {
		slog.Error("Failed to create backup backend", "error", err)
		os.Exit(1)
	}

	if *dryRun {
		if err := dryRunMode(ctx, cli, *mode); err != nil {
			slog.Error("Dry run failed", "error", err)
			os.Exit(1)
		}
		return
	}

	heartbeatHost := ""
	if *heartbeatURL != "" {
		heartbeatHost, err = hostIdentity(ctx, cli, *resticHost)
		if err != nil {
			slog.Error("Failed to configure heartbeat", "error", err)
			os.Exit(1)
		}
	}
	backup := func() error {
		coverage, err := run(ctx, cli, backendImpl, *mode)
		sendHeartbeat(ctx, *heartbeatURL, heartbeatHost, time.Now(), coverage, err == nil)
		return err
	}

	if *daemon > 0 {
		runDaemon(ctx, *daemon, backup)
		return
	}

	if *once {
		if err := backup(); err != nil {
			slog.Error("Backup failed", "error", err)
			os.Exit(1)
		}
		slog.Info("Backup completed")
		return
	}

	slog.Error("No action specified: use -once, -dry-run, or -daemon")
	os.Exit(1)
}

// hostIdentity returns the configured host, defaulting to the Docker daemon's name.
func hostIdentity(ctx context.Context, cli dockerAPI, configured string) (string, error) {
	if configured != "" {
		return configured, nil
	}
	// The container's own hostname is its ID, so ask the daemon.
	name, err := cli.daemonName(ctx)
	if err != nil {
		return "", fmt.Errorf("determining host identity: %w", err)
	}
	if name == "" {
		return "", errors.New("determining host identity: docker daemon reported no name")
	}
	return name, nil
}

// newBackend resolves the selected backend. Repository configuration is read
// from the standard restic environment variables by the restic binary itself.
func newBackend(ctx context.Context, name string, cli dockerAPI, backupDirName, resticBinName, host, resticModeName string) (BackupBackend, error) {
	switch name {
	case "local":
		return &LocalTarBackend{cli: cli, backupDir: backupDirName}, nil
	case "restic":
		host, err := hostIdentity(ctx, cli, host)
		if err != nil {
			return nil, err
		}
		mode := resticModeName
		if mode == "" {
			mode = resticModeTar
		}
		backend := &ResticBackend{
			cli:       cli,
			resticBin: resticBinName,
			host:      host,
			mode:      mode,
			// Files mode stages under the backup directory, in its own
			// subtree so it never mixes with local-mode archives.
			stagingDir: filepath.Join(backupDirName, "staging"),
		}
		if backend.mode == resticModeTar {
			// Only tar mode spawns the export-volume subcommand.
			selfPath, err := os.Executable()
			if err != nil {
				return nil, fmt.Errorf("resolving bailer executable for export-volume: %w", err)
			}
			backend.selfPath = selfPath
		}
		return backend, nil
	default:
		return nil, fmt.Errorf("unknown backend %q, must be 'local' or 'restic'", name)
	}
}
