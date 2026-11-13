package executor

import (
	"bytes"
	"context"
	"io"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

type DockerExecutor struct {
	cli *client.Client
}

func NewDockerExecutor() (*DockerExecutor, error) {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, err
	}
	cli.NegotiateAPIVersion(context.Background())
	return &DockerExecutor{cli}, nil
}

func (d *DockerExecutor) Ping(ctx context.Context) error {
	_, err := d.cli.Ping(ctx)
	return err
}

func (d *DockerExecutor) Execute(ctx context.Context, task Task) (Result, error) {
	_, _, err := d.cli.ImageInspectWithRaw(ctx, task.Image)
	if err != nil {
		if !client.IsErrNotFound(err) {
			return Result{}, err
		}
		// Image not present locally, pull from registry
		reader, err := d.cli.ImagePull(ctx, task.Image, types.ImagePullOptions{})
		if err != nil {
			return Result{}, err
		}
		if _, copyErr := io.Copy(io.Discard, reader); copyErr != nil {
			_ = reader.Close()
			return Result{}, copyErr
		}
		if closeErr := reader.Close(); closeErr != nil {
			return Result{}, closeErr
		}
	}

	resp, err := d.cli.ContainerCreate(ctx,
		&container.Config{
			Image: task.Image,
			Cmd:   task.Cmd,
		},
		&container.HostConfig{
			Resources: container.Resources{
				Memory:   int64(task.ResourceRequirement.Memory()),
				NanoCPUs: int64(task.ResourceRequirement.CPU() * 1e9),
			},
		},
		nil, nil, "",
	)
	if err != nil {
		return Result{}, err
	}

	// Cleanup
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = d.cli.ContainerRemove(cleanup, resp.ID, container.RemoveOptions{Force: true})
	}()

	// Start the container
	err = d.cli.ContainerStart(ctx, resp.ID, container.StartOptions{})
	if err != nil {
		return Result{}, err
	}

	// Wait for the container to stop running
	statusCh, errCh := d.cli.ContainerWait(ctx, resp.ID, container.WaitConditionNotRunning)
	select {
	case err := <-errCh:
		return Result{}, err
	case <-statusCh:
		// Container exited successfully
	}

	// Fetch and demultiplex container logs directly to worker stdout/stderr
	out, err := d.cli.ContainerLogs(ctx, resp.ID, container.LogsOptions{ShowStdout: true, ShowStderr: true})
	if err != nil {
		return Result{}, err
	}
	defer out.Close()

	var stdout, stderr bytes.Buffer
	if _, err := stdcopy.StdCopy(&stdout, &stderr, out); err != nil {
		return Result{}, err
	}
	return Result{Output: stdout.String() + stderr.String()}, nil
}
