package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

// outputLimit caps how much captured command output is included in an error.
const outputLimit = 1024

type dockerAPI interface {
	listContainers(ctx context.Context) ([]container.Summary, error)
	copyFromContainer(ctx context.Context, containerID, srcPath string) (io.ReadCloser, error)
	execCommand(ctx context.Context, containerID, user, cmd string) error
	imageInspect(ctx context.Context, image string) (image.InspectResponse, error)
	imagePull(ctx context.Context, image string) (io.ReadCloser, error)
	containerCreate(ctx context.Context, config container.Config, hostConfig container.HostConfig) (container.CreateResponse, error)
	containerStart(ctx context.Context, containerID string) error
	containerWait(ctx context.Context, containerID string, condition container.WaitCondition) (<-chan container.WaitResponse, <-chan error)
	containerRemove(ctx context.Context, containerID string, options container.RemoveOptions) error
	containerLogs(ctx context.Context, containerID string, options container.LogsOptions) (io.ReadCloser, error)
	daemonName(ctx context.Context) (string, error)
}

type dockerClient struct {
	*client.Client
}

func (c dockerClient) daemonName(ctx context.Context) (string, error) {
	info, err := c.Info(ctx)
	if err != nil {
		return "", err
	}
	return info.Name, nil
}

func (c dockerClient) listContainers(ctx context.Context) ([]container.Summary, error) {
	return c.ContainerList(ctx, container.ListOptions{All: true})
}

func (c dockerClient) copyFromContainer(ctx context.Context, containerID, srcPath string) (io.ReadCloser, error) {
	r, _, err := c.CopyFromContainer(ctx, containerID, srcPath)
	return r, err
}

func (c dockerClient) execCommand(ctx context.Context, containerID, user, cmd string) error {
	execCreate, err := c.ContainerExecCreate(ctx, containerID, container.ExecOptions{
		Cmd:          []string{"sh", "-c", cmd},
		User:         user,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return fmt.Errorf("creating exec: %w", err)
	}

	hijacked, err := c.ContainerExecAttach(ctx, execCreate.ID, container.ExecAttachOptions{})
	if err != nil {
		return fmt.Errorf("attaching exec: %w", err)
	}
	defer hijacked.Close()

	if err := c.ContainerExecStart(ctx, execCreate.ID, container.ExecStartOptions{}); err != nil {
		return fmt.Errorf("starting exec: %w", err)
	}

	// The exec stream is multiplexed (no TTY): demux stdout and stderr into
	// one buffer so failures can carry the command's output.
	var out bytes.Buffer
	if _, err := stdcopy.StdCopy(&out, &out, hijacked.Reader); err != nil {
		return fmt.Errorf("reading exec output: %w", err)
	}

	inspect, err := c.ContainerExecInspect(ctx, execCreate.ID)
	if err != nil {
		return fmt.Errorf("inspecting exec: %w", err)
	}

	if inspect.ExitCode != 0 {
		return fmt.Errorf("exec exited with code %d: %s", inspect.ExitCode, outputSummary(out.String()))
	}

	return nil
}

// outputSummary returns the tail of a command's output for inclusion in an
// error message; failures print their reason at the end.
func outputSummary(out string) string {
	out = strings.TrimSpace(out)
	if out == "" {
		return "no output"
	}
	if len(out) > outputLimit {
		out = "..." + out[len(out)-outputLimit:]
	}
	return out
}

// readMuxedOutput drains a non-TTY docker stream (exec output or container
// logs), demultiplexing stdout/stderr frames into one buffer.
func readMuxedOutput(r io.Reader) string {
	var buf bytes.Buffer
	// On a mid-stream error keep whatever was decoded; a partial tail still
	// beats nothing.
	_, _ = stdcopy.StdCopy(&buf, &buf, r)
	return buf.String()
}

func (c dockerClient) imageInspect(ctx context.Context, ref string) (image.InspectResponse, error) {
	return c.ImageInspect(ctx, ref)
}

func (c dockerClient) imagePull(ctx context.Context, ref string) (io.ReadCloser, error) {
	return c.ImagePull(ctx, ref, image.PullOptions{})
}

func (c dockerClient) containerCreate(ctx context.Context, config container.Config, hostConfig container.HostConfig) (container.CreateResponse, error) {
	return c.ContainerCreate(ctx, &config, &hostConfig, nil, nil, "")
}

func (c dockerClient) containerStart(ctx context.Context, containerID string) error {
	return c.ContainerStart(ctx, containerID, container.StartOptions{})
}

func (c dockerClient) containerWait(ctx context.Context, containerID string, condition container.WaitCondition) (<-chan container.WaitResponse, <-chan error) {
	return c.ContainerWait(ctx, containerID, condition)
}

func (c dockerClient) containerRemove(ctx context.Context, containerID string, options container.RemoveOptions) error {
	return c.ContainerRemove(ctx, containerID, options)
}

func (c dockerClient) containerLogs(ctx context.Context, containerID string, options container.LogsOptions) (io.ReadCloser, error) {
	return c.ContainerLogs(ctx, containerID, options)
}
