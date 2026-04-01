package orchestrator

import (
	"context"

	"github.com/docker/docker/api/types/container"
)

// RemoveContainer stops and removes a container by name/ID. Errors are ignored
// for containers that don't exist.
func (o *Orchestrator) RemoveContainer(ctx context.Context, name string) {
	timeout := stopTimeout
	o.Docker.ContainerStop(ctx, name, container.StopOptions{Timeout: &timeout})
	o.Docker.ContainerRemove(ctx, name, container.RemoveOptions{Force: true})
}

// StopContainer gracefully stops a container without removing it.
func (o *Orchestrator) StopContainer(ctx context.Context, name string) error {
	timeout := stopTimeout
	return o.Docker.ContainerStop(ctx, name, container.StopOptions{Timeout: &timeout})
}

// StartContainer starts a previously stopped container.
func (o *Orchestrator) StartContainer(ctx context.Context, id string) error {
	return o.Docker.ContainerStart(ctx, id, container.StartOptions{})
}
