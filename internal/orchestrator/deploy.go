package orchestrator

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/go-connections/nat"
)

var (
	errorLevelPattern = regexp.MustCompile(`"level"\s*:\s*"(error|critical)"`)
	http5xxPattern    = regexp.MustCompile(`"http_status_code"\s*:\s*5\d{2}`)
	dlqPattern        = regexp.MustCompile(`dead.letter|dlq|dead_letter`)
	uncaughtPattern   = regexp.MustCompile(`(?i)uncaught exception`)
)

const checkInterval = 5 * time.Second

type DeployConfig struct {
	Service        string
	Image          string
	ObserveSeconds int
	ErrorThreshold int
	CandidateOnly       bool
	NetworkMask    bool
}

func (o *Orchestrator) Deploy(ctx context.Context, cfg DeployConfig) error {
	if cfg.CandidateOnly {
		return o.deployCandidateOnly(ctx, cfg)
	}
	return o.deployParallel(ctx, cfg)
}

func (o *Orchestrator) deployParallel(ctx context.Context, cfg DeployConfig) error {
	svc, ok := o.Project.Services[cfg.Service]
	if !ok {
		return fmt.Errorf("service %q not found in compose file", cfg.Service)
	}

	candidate := CandidateName(cfg.Service)

	if err := o.ensureImage(ctx, cfg.Image); err != nil {
		return err
	}

	originalID, err := o.FindComposeContainer(ctx, cfg.Service)
	if err != nil {
		return fmt.Errorf("find original container: %w", err)
	}

	o.RemoveContainer(ctx, candidate)

	fmt.Printf("==> Creating candidate %s with %s\n", candidate, cfg.Image)
	candidateID, err := o.createCandidate(ctx, svc, cfg.Service, candidate, cfg.Image, cfg.NetworkMask)
	if err != nil {
		return fmt.Errorf("create candidate: %w", err)
	}

	if err := o.Docker.ContainerStart(ctx, candidateID, container.StartOptions{}); err != nil {
		o.RemoveContainer(ctx, candidate)
		return fmt.Errorf("start candidate: %w", err)
	}

	if svc.HealthCheck != nil && !svc.HealthCheck.Disable {
		fmt.Printf("==> Waiting for %s to be healthy...\n", candidate)
		if err := o.waitHealthy(ctx, candidateID, healthCheckTimeout(svc.HealthCheck)); err != nil {
			o.RemoveContainer(ctx, candidate)
			return fmt.Errorf("%s never became healthy: %w", candidate, err)
		}
		fmt.Printf("  %s is healthy\n", candidate)
	}

	fmt.Printf("==> Both %s and %s serving traffic, watching %s for errors...\n", cfg.Service, candidate, candidate)
	healthy := o.watch(ctx, candidateID, cfg.ObserveSeconds, cfg.ErrorThreshold)
	if !healthy {
		fmt.Printf("==> Rolling back: removing %s (%s was never stopped)\n", candidate, cfg.Service)
		o.RemoveContainer(ctx, candidate)
		return fmt.Errorf("deploy failed — %s removed, %s still serving", candidate, cfg.Service)
	}

	fmt.Printf("==> Stopping %s\n", cfg.Service)
	o.StopContainer(ctx, originalID)

	return o.finalize(ctx, svc, cfg, candidate)
}

func (o *Orchestrator) deployCandidateOnly(ctx context.Context, cfg DeployConfig) error {
	svc, ok := o.Project.Services[cfg.Service]
	if !ok {
		return fmt.Errorf("service %q not found in compose file", cfg.Service)
	}

	candidate := CandidateName(cfg.Service)

	if err := o.ensureImage(ctx, cfg.Image); err != nil {
		return err
	}

	if _, err := o.FindComposeContainer(ctx, cfg.Service); err != nil {
		return fmt.Errorf("find original container: %w", err)
	}

	o.RemoveContainer(ctx, candidate)

	fmt.Printf("==> Creating candidate %s with %s\n", candidate, cfg.Image)
	candidateID, err := o.createCandidate(ctx, svc, cfg.Service, candidate, cfg.Image, cfg.NetworkMask)
	if err != nil {
		return fmt.Errorf("create candidate: %w", err)
	}

	fmt.Printf("==> Stopping %s (candidate-only mode)\n", cfg.Service)
	if err := o.ComposeStop(ctx, cfg.Service); err != nil {
		o.RemoveContainer(ctx, candidate)
		return fmt.Errorf("stop original: %w", err)
	}

	if err := o.Docker.ContainerStart(ctx, candidateID, container.StartOptions{}); err != nil {
		fmt.Printf("==> Candidate failed to start, restarting %s\n", cfg.Service)
		o.RemoveContainer(ctx, candidate)
		o.ComposeUp(ctx, cfg.Service)
		return fmt.Errorf("start candidate: %w", err)
	}

	if svc.HealthCheck != nil && !svc.HealthCheck.Disable {
		fmt.Printf("==> Waiting for %s to be healthy...\n", candidate)
		if err := o.waitHealthy(ctx, candidateID, healthCheckTimeout(svc.HealthCheck)); err != nil {
			fmt.Printf("==> %s unhealthy, rolling back to %s\n", candidate, cfg.Service)
			o.RemoveContainer(ctx, candidate)
			o.ComposeUp(ctx, cfg.Service)
			return fmt.Errorf("%s never became healthy: %w", candidate, err)
		}
		fmt.Printf("  %s is healthy\n", candidate)
	}

	fmt.Printf("==> Watching %s for errors (candidate-only, %s is stopped)...\n", candidate, cfg.Service)
	healthy := o.watch(ctx, candidateID, cfg.ObserveSeconds, cfg.ErrorThreshold)
	if !healthy {
		fmt.Printf("==> Rolling back: removing %s, restarting %s\n", candidate, cfg.Service)
		o.RemoveContainer(ctx, candidate)
		o.ComposeUp(ctx, cfg.Service)
		return fmt.Errorf("deploy failed — rolled back to %s", cfg.Service)
	}

	return o.finalize(ctx, svc, cfg, candidate)
}

func (o *Orchestrator) finalize(ctx context.Context, svc types.ServiceConfig, cfg DeployConfig, candidate string) error {
	fmt.Printf("==> Finalizing: updating %s image to %s\n", cfg.Service, cfg.Image)
	if err := UpdateImagesEnv(o.ImagesFile, cfg.Service, cfg.Image); err != nil {
		fmt.Fprintf(os.Stderr, "  warning: could not update images.env: %v\n", err)
		fmt.Fprintf(os.Stderr, "  %s is serving traffic with %s — update the image in images.env manually\n", candidate, cfg.Image)
		return nil
	}

	fmt.Printf("==> Starting %s with new image\n", cfg.Service)
	if err := o.ComposeUp(ctx, cfg.Service); err != nil {
		fmt.Fprintf(os.Stderr, "  warning: compose up failed: %v\n", err)
		fmt.Fprintf(os.Stderr, "  %s is still serving traffic — run 'docker compose up -d %s' manually\n", candidate, cfg.Service)
		return nil
	}

	if svc.HealthCheck != nil && !svc.HealthCheck.Disable {
		newID, err := o.FindComposeContainer(ctx, cfg.Service)
		if err == nil {
			fmt.Printf("==> Waiting for restarted %s to be healthy...\n", cfg.Service)
			if err := o.waitHealthy(ctx, newID, healthCheckTimeout(svc.HealthCheck)); err != nil {
				fmt.Fprintf(os.Stderr, "  warning: restarted service unhealthy: %v\n", err)
				fmt.Fprintf(os.Stderr, "  keeping candidate %s as backup — remove manually when ready\n", candidate)
				return nil
			}
		}
	}

	fmt.Printf("==> Removing candidate %s\n", candidate)
	o.RemoveContainer(ctx, candidate)

	fmt.Printf("==> Deploy complete: %s is now running %s\n", cfg.Service, cfg.Image)
	return nil
}

func (o *Orchestrator) createCandidate(ctx context.Context, svc types.ServiceConfig, serviceName, name, img string, networkMask bool) (string, error) {
	var env []string
	for k, v := range svc.Environment {
		if v != nil {
			env = append(env, k+"="+*v)
		}
	}

	exposedPorts := nat.PortSet{}
	for _, p := range svc.Expose {
		exposedPorts[nat.Port(string(p)+"/tcp")] = struct{}{}
	}

	var hc *container.HealthConfig
	if svc.HealthCheck != nil && !svc.HealthCheck.Disable {
		hc = &container.HealthConfig{Test: svc.HealthCheck.Test}
		if svc.HealthCheck.Interval != nil {
			hc.Interval = time.Duration(*svc.HealthCheck.Interval)
		}
		if svc.HealthCheck.Timeout != nil {
			hc.Timeout = time.Duration(*svc.HealthCheck.Timeout)
		}
		if svc.HealthCheck.Retries != nil {
			hc.Retries = int(*svc.HealthCheck.Retries)
		}
		if svc.HealthCheck.StartPeriod != nil {
			hc.StartPeriod = time.Duration(*svc.HealthCheck.StartPeriod)
		}
	}

	cfg := &container.Config{
		Image:        img,
		Env:          env,
		ExposedPorts: exposedPorts,
		Healthcheck:  hc,
		Cmd:          []string(svc.Command),
		Entrypoint:   []string(svc.Entrypoint),
		Labels: map[string]string{
			"flip.managed": "true",
			"flip.candidate": "true",
			"flip.service": name,
		},
	}

	sourceDir := o.Project.WorkingDir
	var binds []string
	for _, v := range svc.Volumes {
		if v.Type != "bind" {
			continue
		}
		source := v.Source
		if !filepath.IsAbs(source) {
			source = filepath.Join(sourceDir, source)
		}
		bind := source + ":" + v.Target
		if v.ReadOnly {
			bind += ":ro"
		}
		binds = append(binds, bind)
	}

	hostCfg := &container.HostConfig{Binds: binds}

	resp, err := o.Docker.ContainerCreate(ctx, cfg, hostCfg, nil, nil, name)
	if err != nil {
		return "", err
	}

	networks := svc.Networks
	if len(networks) == 0 {
		networks = map[string]*types.ServiceNetworkConfig{"default": nil}
	}
	for netName, netCfg := range networks {
		networkID, err := o.FindNetwork(ctx, netName)
		if err != nil {
			o.Docker.ContainerRemove(ctx, resp.ID, container.RemoveOptions{Force: true})
			return "", fmt.Errorf("find network %q: %w", netName, err)
		}
		var aliases []string
		if networkMask {
			aliases = append(aliases, serviceName)
		}
		if netCfg != nil {
			for _, a := range netCfg.Aliases {
				if a != serviceName {
					aliases = append(aliases, a)
				}
			}
		}
		if err := o.Docker.NetworkConnect(ctx, networkID, resp.ID, &network.EndpointSettings{
			Aliases: aliases,
		}); err != nil {
			o.Docker.ContainerRemove(ctx, resp.ID, container.RemoveOptions{Force: true})
			return "", fmt.Errorf("connect to network %q: %w", netName, err)
		}
	}

	return resp.ID, nil
}

func (o *Orchestrator) ensureImage(ctx context.Context, img string) error {
	if _, _, err := o.Docker.ImageInspectWithRaw(ctx, img); err == nil {
		fmt.Printf("==> Using local image %s\n", img)
		return nil
	}
	fmt.Printf("==> Pulling %s\n", img)
	reader, err := o.Docker.ImagePull(ctx, img, image.PullOptions{})
	if err != nil {
		return fmt.Errorf("pull %s: %w", img, err)
	}
	io.Copy(io.Discard, reader)
	reader.Close()
	return nil
}

func (o *Orchestrator) waitHealthy(ctx context.Context, containerID string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		info, err := o.Docker.ContainerInspect(ctx, containerID)
		if err != nil {
			return fmt.Errorf("inspect: %w", err)
		}
		if info.State.Health != nil {
			switch info.State.Health.Status {
			case "healthy":
				return nil
			case "unhealthy":
				return fmt.Errorf("container is unhealthy")
			}
		} else if info.State.Running {
			return nil
		}
		time.Sleep(2 * time.Second)
	}
	return fmt.Errorf("timeout after %s", timeout)
}

func (o *Orchestrator) watch(ctx context.Context, containerID string, watchSeconds, errorThreshold int) bool {
	watchDuration := time.Duration(watchSeconds) * time.Second
	fmt.Printf("==> Watching for %s (error threshold: %d/min)...\n", watchDuration, errorThreshold)

	var elapsed time.Duration
	var errorTimestamps []time.Time
	totalErrors := 0

	for elapsed < watchDuration {
		time.Sleep(checkInterval)
		elapsed += checkInterval
		now := time.Now()

		output, err := o.LogsSince(ctx, containerID, checkInterval)
		if err != nil {
			fmt.Printf("    [%s/%s] warning: could not read logs: %v\n", elapsed, watchDuration, err)
			continue
		}

		newErrors := countErrors(output)
		totalErrors += newErrors
		for range newErrors {
			errorTimestamps = append(errorTimestamps, now)
		}

		cutoff := now.Add(-time.Minute)
		pruned := errorTimestamps[:0]
		for _, ts := range errorTimestamps {
			if ts.After(cutoff) {
				pruned = append(pruned, ts)
			}
		}
		errorTimestamps = pruned

		errorsPerMin := len(errorTimestamps)
		remaining := (watchDuration - elapsed) / time.Second

		fmt.Printf("    [%s/%s] errors: %d, rate: %d/min, total: %d (%ds remaining)\n",
			elapsed, watchDuration, newErrors, errorsPerMin, totalErrors, remaining)

		if errorsPerMin >= errorThreshold {
			fmt.Printf("\n==> ERROR RATE %d/min >= %d/min threshold. Rolling back.\n", errorsPerMin, errorThreshold)

			allOutput, _ := o.LogsSince(ctx, containerID, watchDuration)
			if errors := recentErrors(allOutput, 5); len(errors) > 0 {
				fmt.Println("\n    Recent errors:")
				for _, line := range errors {
					fmt.Printf("    %s\n", line)
				}
			}
			return false
		}
	}

	fmt.Printf("\n==> Healthy after %s (total errors: %d, threshold: %d/min)\n", watchDuration, totalErrors, errorThreshold)
	return true
}

func healthCheckTimeout(hc *types.HealthCheckConfig) time.Duration {
	var total time.Duration
	if hc.StartPeriod != nil {
		total += time.Duration(*hc.StartPeriod)
	}
	interval := 30 * time.Second
	if hc.Interval != nil {
		interval = time.Duration(*hc.Interval)
	}
	retries := uint64(3)
	if hc.Retries != nil {
		retries = *hc.Retries
	}
	total += interval * time.Duration(retries+1)
	if total < 60*time.Second {
		total = 60 * time.Second
	}
	return total
}

// ServiceEnvKey: "worker-lead-messages-sync" → "IMAGE_WORKER_LEAD_MESSAGES_SYNC"
func ServiceEnvKey(serviceName string) string {
	return "IMAGE_" + strings.ToUpper(strings.ReplaceAll(serviceName, "-", "_"))
}

func ResolveImageTag(imagesFile, serviceName, tag string) (string, error) {
	key := ServiceEnvKey(serviceName)
	data, err := os.ReadFile(imagesFile)
	if err != nil {
		return "", fmt.Errorf("read images.env: %w", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, key+"=") {
			current := strings.TrimPrefix(line, key+"=")
			if idx := strings.LastIndex(current, ":"); idx != -1 {
				return current[:idx] + ":" + tag, nil
			}
			return current + ":" + tag, nil
		}
	}
	return "", fmt.Errorf("no image found for service %q in %s", serviceName, imagesFile)
}

func UpdateImagesEnv(imagesFile, serviceName, newImage string) error {
	key := ServiceEnvKey(serviceName)

	data, err := os.ReadFile(imagesFile)
	if err != nil && !os.IsNotExist(err) {
		return err
	}

	lines := strings.Split(string(data), "\n")
	found := false
	for i, line := range lines {
		if strings.HasPrefix(line, key+"=") {
			lines[i] = key + "=" + newImage
			found = true
			break
		}
	}
	if !found {
		for len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		lines = append(lines, key+"="+newImage)
	}

	if err := os.WriteFile(imagesFile, []byte(strings.Join(lines, "\n")+"\n"), 0644); err != nil {
		return err
	}

	os.Setenv(key, newImage)
	return nil
}

func isErrorLine(line string) bool {
	return errorLevelPattern.MatchString(line) ||
		http5xxPattern.MatchString(line) ||
		dlqPattern.MatchString(line) ||
		uncaughtPattern.MatchString(line)
}

func countErrors(output string) int {
	count := 0
	for _, line := range strings.Split(output, "\n") {
		if isErrorLine(line) {
			count++
		}
	}
	return count
}

func recentErrors(output string, limit int) []string {
	var matches []string
	for _, line := range strings.Split(output, "\n") {
		if isErrorLine(line) {
			matches = append(matches, line)
		}
	}
	if len(matches) > limit {
		matches = matches[len(matches)-limit:]
	}
	return matches
}
