package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
)

func runDaemon(ctx context.Context, interval time.Duration, backup func() error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	slog.Info("Running in mode", "interval", interval)

	for {
		slog.Info("Starting scheduled backup")
		if err := backup(); err != nil {
			slog.Error("Scheduled backup failed", "error", err)
		} else {
			slog.Info("Scheduled backup completed")
		}

		select {
		case <-ctx.Done():
			slog.Info("Shutting down")
			return
		case <-ticker.C:
		}
	}
}

func run(ctx context.Context, cli dockerAPI, backend BackupBackend, mode string) (map[string]bool, error) {
	var errs []error

	containers, err := cli.listContainers(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}

	coverage := make(map[string]bool)
	for _, c := range containers {
		name := containerName(c)
		log := slog.With("container", name, "id", c.ID[:12])

		volumes := filterVolumes(mode, c.Mounts, c.Labels)
		if len(volumes) == 0 {
			log.Debug("No volumes to backup, skipping")
			continue
		}

		for _, vol := range volumes {
			if vol.Type == mount.TypeVolume {
				if _, seen := coverage[vol.Name]; !seen {
					coverage[vol.Name] = false
				}
			}
		}

		// Without its dump, a snapshot would replace the last good one.
		if c.State != "running" && needsExecDump(c.Labels) {
			log.Warn("Pre-backup command needs a running container, skipping container", "state", c.State)
			continue
		}

		log.Info("Processing container", "volumes", len(volumes), "running", c.State == "running")

		if c.State == "running" {
			if argv, ok := c.Labels[labelHelperPreCmd]; ok {
				image, hasImage := c.Labels[labelHelperImage]
				if !hasImage {
					log.Error("Helper pre-backup command set but no helper image, skipping container")
					errs = append(errs, fmt.Errorf("%s: helper pre-backup command set but no helper image", name))
					continue
				}
				if cmd, ok := c.Labels[labelPreBackupCmd]; ok {
					log.Debug("Helper pre-backup command set, skipping exec pre-backup command", "cmd", cmd)
				}
				log.Debug("Running helper pre-backup command", "image", image, "cmd", argv)
				if err := runHelper(ctx, cli, name, image, argv, c.Mounts); err != nil {
					log.Error("Helper pre-backup command failed, skipping container", "error", err)
					errs = append(errs, fmt.Errorf("%s: helper pre-backup command: %w", name, err))
					continue
				}
			} else if cmd, ok := c.Labels[labelPreBackupCmd]; ok {
				log.Debug("Running pre-backup command", "cmd", cmd, "user", c.Labels[labelExecUser])
				if err := cli.execCommand(ctx, c.ID, c.Labels[labelExecUser], cmd); err != nil {
					log.Error("Pre-backup command failed, skipping container", "error", err)
					errs = append(errs, fmt.Errorf("%s: pre-backup command: %w", name, err))
					continue
				}
			}
		}

		for _, vol := range volumes {
			volLog := log.With("volume", mountIdentifier(vol), "type", vol.Type, "destination", vol.Destination)
			volLog.Info("Backing up volume")
			request := BackupRequest{
				ContainerID:   c.ID,
				ContainerName: name,
				Mount:         vol,
			}
			if err := backend.Backup(ctx, request); err != nil {
				volLog.Error("Failed to backup volume", "error", err)
				errs = append(errs, fmt.Errorf("%s: %s: %w", name, mountIdentifier(vol), err))
			} else if vol.Type == mount.TypeVolume {
				coverage[vol.Name] = true
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				errs = append(errs, fmt.Errorf("backup cancelled: %w", ctxErr))
				return nil, errors.Join(errs...)
			}
		}

		if c.State == "running" {
			if argv, ok := c.Labels[labelHelperPostCmd]; ok {
				image, hasImage := c.Labels[labelHelperImage]
				if !hasImage {
					log.Error("Helper post-backup command set but no helper image")
					errs = append(errs, fmt.Errorf("%s: helper post-backup command set but no helper image", name))
				} else {
					if cmd, ok := c.Labels[labelPostBackupCmd]; ok {
						log.Debug("Helper post-backup command set, skipping exec post-backup command", "cmd", cmd)
					}
					log.Debug("Running helper post-backup command", "image", image, "cmd", argv)
					if err := runHelper(ctx, cli, name, image, argv, c.Mounts); err != nil {
						log.Error("Helper post-backup command failed", "error", err)
						errs = append(errs, fmt.Errorf("%s: helper post-backup command: %w", name, err))
					}
				}
			} else if cmd, ok := c.Labels[labelPostBackupCmd]; ok {
				log.Debug("Running post-backup command", "cmd", cmd, "user", c.Labels[labelExecUser])
				if err := cli.execCommand(ctx, c.ID, c.Labels[labelExecUser], cmd); err != nil {
					log.Error("Post-backup command failed", "error", err)
					errs = append(errs, fmt.Errorf("%s: post-backup command: %w", name, err))
				}
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, errors.Join(append(errs, err)...)
	}
	return coverage, errors.Join(errs...)
}

// needsExecDump reports whether the container's backup relies on a command run
// inside it; a helper pre-backup command takes precedence over that.
func needsExecDump(labels map[string]string) bool {
	_, helper := labels[labelHelperPreCmd]
	_, command := labels[labelPreBackupCmd]
	return command && !helper
}

func dryRunMode(ctx context.Context, cli dockerAPI, mode string) error {
	containers, err := cli.listContainers(ctx)
	if err != nil {
		return fmt.Errorf("listing containers: %w", err)
	}

	fmt.Printf("%-30s %-20s %-10s %-30s %s\n", "CONTAINER", "VOLUME", "TYPE", "DESTINATION", "BACKUP")
	fmt.Printf("%s\n", strings.Repeat("-", 113))

	type row struct {
		container  string
		volume     string
		mountType  string
		dest       string
		backup     string
		willBackup bool
	}
	var rows []row

	for _, c := range containers {
		name := containerName(c)
		if len(c.Mounts) == 0 {
			rows = append(rows, row{name, "-", "-", "-", "no (no mounts)", false})
			continue
		}

		filtered := filterVolumes(mode, c.Mounts, c.Labels)
		skipped := c.State != "running" && needsExecDump(c.Labels)
		filteredSet := make(map[string]bool, len(filtered))
		for _, v := range filtered {
			filteredSet[mountIdentifier(v)] = true
		}

		for _, m := range c.Mounts {
			if m.Type != mount.TypeVolume && m.Type != mount.TypeBind {
				continue
			}
			id := mountIdentifier(m)
			willBackup := filteredSet[id]
			backupStr := "yes"
			if !willBackup {
				backupStr = "no (filtered)"
			} else if skipped {
				willBackup = false
				backupStr = "no (not running)"
			}
			rows = append(rows, row{name, id, string(m.Type), m.Destination, backupStr, willBackup})
		}
	}

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].willBackup != rows[j].willBackup {
			return rows[i].willBackup
		}
		return rows[i].container < rows[j].container
	})

	for _, r := range rows {
		fmt.Printf("%-30s %-20s %-10s %-30s %s\n", r.container, r.volume, r.mountType, r.dest, r.backup)
	}

	return nil
}

func filterVolumes(mode string, mounts []container.MountPoint, labels map[string]string) []container.MountPoint {
	var names map[string]bool
	switch mode {
	case "include":
		if _, ok := labels[labelInclude]; !ok {
			return nil
		}
		names = parseVolumeList(labels[labelInclude])
	case "exclude":
		names = parseVolumeList(labels[labelExclude])
	}

	var result []container.MountPoint
	for _, m := range mounts {
		if m.Type != mount.TypeVolume && m.Type != mount.TypeBind {
			continue
		}
		if m.Destination == "/var/run/docker.sock" {
			continue
		}
		if mode == "exclude" && len(names) > 0 && mountMatches(names, m) {
			continue
		}
		if mode == "include" && !mountMatches(names, m) {
			continue
		}
		result = append(result, m)
	}
	return result
}

func mountIdentifier(m container.MountPoint) string {
	if m.Type == mount.TypeBind {
		return m.Destination
	}
	return m.Name
}

func mountMatches(names map[string]bool, m container.MountPoint) bool {
	if names["*"] {
		return true
	}
	return names[m.Destination]
}

func parseVolumeList(s string) map[string]bool {
	if s == "" {
		return nil
	}
	result := make(map[string]bool)
	for name := range strings.SplitSeq(s, ",") {
		name = strings.TrimSpace(name)
		if name != "" {
			result[name] = true
		}
	}
	return result
}

func containerName(c container.Summary) string {
	if len(c.Names) > 0 {
		return strings.TrimPrefix(c.Names[0], "/")
	}
	return c.ID[:12]
}
