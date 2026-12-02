package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/docker/docker/api/types/container"
)

// fillThreadOwners sets ThreadOwner on every thread failure whose origin it
// can place in a test. Lookups are cached for the whole run, so it only starts
// a container the first time a line shows up. Not finding an owner isn't an
// error: the failure just gets reported without one.
func (d *DockerRunner) fillThreadOwners(ctx context.Context, trialDir string, tests []TestOutcome) {
	var missing []string
	for _, t := range tests {
		if t.ThreadOrigin == "" {
			continue
		}
		if _, ok := d.owners.Load(t.ThreadOrigin); !ok && !contains(missing, t.ThreadOrigin) {
			missing = append(missing, t.ThreadOrigin)
		}
	}
	if len(missing) > 0 {
		found, err := d.lookupOwners(ctx, trialDir, missing)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: couldn't look up which test started a thread: %v\n", err)
			return // try again next time it shows up
		}
		for _, loc := range missing {
			d.owners.Store(loc, found[loc]) // "" when it's not in a test, so we don't look again
		}
	}
	for i := range tests {
		if owner, ok := d.owners.Load(tests[i].ThreadOrigin); ok {
			tests[i].ThreadOwner = owner.(string)
		}
	}
}

func (d *DockerRunner) lookupOwners(ctx context.Context, trialDir string, locs []string) (map[string]string, error) {
	// some images only have python3, some only python
	cmd := append([]string{"sh", "-c", `exec "$(command -v python3 || command -v python)" -c "$0" "$@"`,
		findOwners, "/results/owners.json"}, locs...)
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

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
