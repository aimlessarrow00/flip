package orchestrator

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	composecli "github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

const (
	composeProjectLabel = "com.docker.compose.project"
	composeServiceLabel = "com.docker.compose.service"
	composeNetworkLabel = "com.docker.compose.network"

	stopTimeout = 10
)

type Orchestrator struct {
	Docker      *client.Client
	Project     *types.Project
	ComposeFile string
	ImagesFile  string
}

func New(ctx context.Context, composeFile string) (*Orchestrator, error) {
	abs, err := filepath.Abs(composeFile)
	if err != nil {
		return nil, fmt.Errorf("resolve path: %w", err)
	}

	imagesFile := filepath.Join(filepath.Dir(abs), "images.env")
	if err := loadImagesEnv(imagesFile); err != nil {
		return nil, fmt.Errorf("load images.env: %w", err)
	}

	opts, err := composecli.NewProjectOptions([]string{abs})
	if err != nil {
		return nil, fmt.Errorf("project options: %w", err)
	}
	project, err := opts.LoadProject(ctx)
	if err != nil {
		return nil, fmt.Errorf("load project: %w", err)
	}

	docker, err := client.NewClientWithOpts(
		client.FromEnv,
		client.WithAPIVersionNegotiation(),
	)
	if err != nil {
		return nil, fmt.Errorf("docker client: %w", err)
	}

	return &Orchestrator{Docker: docker, Project: project, ComposeFile: abs, ImagesFile: imagesFile}, nil
}

func loadImagesEnv(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		os.Setenv(key, value)
	}
	return nil
}

func (o *Orchestrator) FindNetwork(ctx context.Context, name string) (string, error) {
	networks, err := o.Docker.NetworkList(ctx, network.ListOptions{
		Filters: filters.NewArgs(
			filters.Arg("label", composeProjectLabel+"="+o.Project.Name),
		),
	})
	if err != nil {
		return "", err
	}
	for _, n := range networks {
		if n.Labels[composeNetworkLabel] == name {
			return n.ID, nil
		}
	}
	return "", fmt.Errorf("network %q not found for project %q — is the compose stack running?", name, o.Project.Name)
}

func (o *Orchestrator) FindComposeContainer(ctx context.Context, serviceName string) (string, error) {
	containers, err := o.Docker.ContainerList(ctx, container.ListOptions{
		Filters: filters.NewArgs(
			filters.Arg("label", composeProjectLabel+"="+o.Project.Name),
			filters.Arg("label", composeServiceLabel+"="+serviceName),
		),
	})
	if err != nil {
		return "", err
	}
	if len(containers) == 0 {
		return "", fmt.Errorf("no container found for service %q in project %q", serviceName, o.Project.Name)
	}
	return containers[0].ID, nil
}

func (o *Orchestrator) ComposeUp(ctx context.Context, services ...string) error {
	args := []string{"compose", "-f", o.ComposeFile, "-p", o.Project.Name, "up", "-d"}
	args = append(args, services...)
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func (o *Orchestrator) ComposeStop(ctx context.Context, services ...string) error {
	args := []string{"compose", "-f", o.ComposeFile, "-p", o.Project.Name, "stop"}
	args = append(args, services...)
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func (o *Orchestrator) LogsSince(ctx context.Context, containerID string, since time.Duration) (string, error) {
	reader, err := o.Docker.ContainerLogs(ctx, containerID, container.LogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Since:      time.Now().Add(-since).Format(time.RFC3339),
	})
	if err != nil {
		return "", err
	}
	defer reader.Close()

	var buf bytes.Buffer
	if _, err := stdcopy.StdCopy(&buf, &buf, reader); err != nil {
		io.Copy(&buf, reader)
	}
	return buf.String(), nil
}

func CandidateName(service string) string {
	return service + "-candidate"
}
