package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/docker/docker/api/types/container"
)

// fillThreadOwners sets ThreadOwner on thread failures, see ownerCache.
func (d *DockerRunner) fillThreadOwners(ctx context.Context, trialDir string, tests []TestOutcome) {
	d.owners.fill(ctx, tests, func(ctx context.Context, locs []string) (map[string]string, error) {
		return d.lookupOwners(ctx, trialDir, locs)
	})
}

func (d *DockerRunner) lookupOwners(ctx context.Context, trialDir string, locs []string) (map[string]string, error) {
	cmd := findOwnersCmd("/results/owners.json", locs)
	created, err := d.cli.ContainerCreate(ctx,
		&container.Config{Image: d.image, Cmd: cmd, Labels: labels},
		&container.HostConfig{Binds: []string{trialDir + ":/results"}}, nil, nil, "")
	if err != nil {
		return nil, err
	}
	defer d.cli.ContainerRemove(context.Background(), created.ID, container.RemoveOptions{Force: true})
	if err := d.cli.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		return nil, err
	}
	statusCh, errCh := d.cli.ContainerWait(ctx, created.ID, container.WaitConditionNotRunning)
	select {
	case err := <-errCh:
		return nil, err
	case <-statusCh:
	}
	b, err := os.ReadFile(filepath.Join(trialDir, "owners.json"))
	if err != nil {
		return nil, fmt.Errorf("no owners.json (is python in the image?): %w", err)
	}
	found := map[string]string{}
	return found, json.Unmarshal(b, &found)
}
