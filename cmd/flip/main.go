package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aimlessarrow00/flip/internal/orchestrator"
	"github.com/urfave/cli/v2"
)

func main() {
	app := &cli.App{
		Name:  "flip",
		Usage: "Soak-tested deployments on top of Docker Compose",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "file",
				Aliases: []string{"f"},
				Value:   "docker-compose.yml",
				Usage:   "path to docker-compose file",
			},
		},
		Commands: []*cli.Command{
			{
				Name:      "deploy",
				Usage:     "Deploy a new image for a service with soak testing",
				ArgsUsage: "<service>",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:    "image",
						Aliases: []string{"i"},
						Usage:   "new image (e.g. registry.digitalocean.com/yelper/api:v2)",
					},
					&cli.StringFlag{
						Name:    "tag",
						Aliases: []string{"t"},
						Usage:   "new tag for the current image (e.g. v2, :v2) — mutually exclusive with --image",
					},
					&cli.StringFlag{
						Name:  "grace",
						Value: "15m",
						Usage: "observation period (e.g. 30s, 15m, 1h)",
					},
					&cli.IntFlag{
						Name:  "max-errors",
						Value: 5,
						Usage: "max errors/min before rollback",
					},
					&cli.BoolFlag{
						Name:    "watch",
						Aliases: []string{"w"},
						Usage:   "watch deployment in foreground",
					},
					&cli.BoolFlag{
						Name:  "candidate-only",
						Usage: "stop original before starting candidate (useful for workers)",
					},
					&cli.BoolFlag{
						Name:  "network-mask",
						Usage: "candidate shares the original's DNS alias (for HTTP services)",
					},
				},
				Subcommands: []*cli.Command{
					{
						Name:  "ls",
						Usage: "List active deployments",
						Action: func(c *cli.Context) error {
							runDeployLs()
							return nil
						},
					},
					{
						Name:      "stop",
						Usage:     "Stop an active deployment",
						ArgsUsage: "<service>",
						Action: func(c *cli.Context) error {
							if c.NArg() < 1 {
								return cli.Exit("usage: flip deploy stop <service>", 1)
							}
							runDeployStop(c.Args().First())
							return nil
						},
					},
				},
				Action: func(c *cli.Context) error {
					if c.NArg() < 1 {
						cli.ShowCommandHelp(c, "deploy")
						return cli.Exit("service argument is required", 1)
					}
					service := c.Args().First()
					img := c.String("image")
					tag := strings.TrimPrefix(c.String("tag"), ":")
					switch {
					case img != "" && tag != "":
						return cli.Exit("--image and --tag are mutually exclusive", 1)
					case img == "" && tag == "":
						cli.ShowCommandHelp(c, "deploy")
						return cli.Exit("--image or --tag is required", 1)
					case tag != "":
						absCompose, _ := filepath.Abs(c.String("file"))
						imagesFile := filepath.Join(filepath.Dir(absCompose), "images.env")
						resolved, err := orchestrator.ResolveImageTag(imagesFile, service, tag)
						if err != nil {
							return cli.Exit(err.Error(), 1)
						}
						img = resolved
					}
					runDeploy(
						c.String("file"),
						service,
						img,
						c.String("grace"),
						c.Int("max-errors"),
						c.Bool("watch"),
						c.Bool("candidate-only"),
						c.Bool("network-mask"),
					)
					return nil
				},
			},
			{
				Name:   "_daemon",
				Hidden: true,
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "service"},
					&cli.StringFlag{Name: "image"},
					&cli.StringFlag{Name: "grace", Value: "15m"},
					&cli.IntFlag{Name: "max-errors", Value: 5},
					&cli.BoolFlag{Name: "candidate-only"},
					&cli.BoolFlag{Name: "network-mask"},
				},
				Action: func(c *cli.Context) error {
					if c.String("service") == "" || c.String("image") == "" {
						return cli.Exit("--service and --image required", 1)
					}
					runDaemon(
						c.String("file"),
						c.String("service"),
						c.String("image"),
						c.String("grace"),
						c.Int("max-errors"),
						c.Bool("candidate-only"),
						c.Bool("network-mask"),
					)
					return nil
				},
			},
		},
	}

	if err := app.Run(os.Args); err != nil {
		fatal(err)
	}
}

func parseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty duration")
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q (use e.g. 30s, 15m, 1h)", s)
	}
	if d > time.Hour {
		return 0, fmt.Errorf("max observe period is 1h, got %s", d)
	}
	if d < 10*time.Second {
		return 0, fmt.Errorf("min observe period is 10s, got %s", d)
	}
	return d, nil
}

func stateDir() string {
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".flip")
	os.MkdirAll(dir, 0755)
	return dir
}

func deployLogPath(service string) string {
	return filepath.Join(stateDir(), fmt.Sprintf("deploy-%s.log", service))
}

func deployPidPath(service string) string {
	return filepath.Join(stateDir(), fmt.Sprintf("deploy-%s.pid", service))
}

func runDeploy(composeFile, service, img, observeFor string, errorThreshold int, watch, candidateOnly, networkMask bool) {
	duration, err := parseDuration(observeFor)
	if err != nil {
		fatal(err)
	}

	// Check for existing deploy
	pidFile := deployPidPath(service)
	if data, err := os.ReadFile(pidFile); err == nil {
		pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
		if pid > 0 {
			if proc, err := os.FindProcess(pid); err == nil {
				if proc.Signal(syscall.Signal(0)) == nil {
					fatal(fmt.Errorf("deploy already running for %s (pid %d). Use 'flip deploy -w -s %s -i <image>' to watch", service, pid, service))
				}
			}
		}
		os.Remove(pidFile)
	}

	flipBin, err := os.Executable()
	if err != nil {
		fatal(fmt.Errorf("cannot find flip binary: %w", err))
	}

	absCompose, _ := filepath.Abs(composeFile)
	logFile := deployLogPath(service)
	daemonArgs := []string{
		"--file", absCompose,
		"_daemon",
		"--service", service,
		"--image", img,
		"--grace", observeFor,
		"--max-errors", strconv.Itoa(errorThreshold),
	}
	if candidateOnly {
		daemonArgs = append(daemonArgs, "--candidate-only")
	}
	if networkMask {
		daemonArgs = append(daemonArgs, "--network-mask")
	}

	logF, err := os.Create(logFile)
	if err != nil {
		fatal(fmt.Errorf("create log file: %w", err))
	}

	cmd := exec.Command(flipBin, daemonArgs...)
	cmd.Stdout = logF
	cmd.Stderr = logF
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		logF.Close()
		fatal(fmt.Errorf("start deploy daemon: %w", err))
	}
	logF.Close()

	os.WriteFile(pidFile, []byte(strconv.Itoa(cmd.Process.Pid)), 0644)

	candidate := orchestrator.CandidateName(service)
	mode := "parallel"
	if candidateOnly {
		mode = "candidate-only"
	}
	fmt.Printf("==> Deploying %s → %s as %s (pid %d, observing for %s, mode: %s)\n", service, img, candidate, cmd.Process.Pid, duration, mode)
	fmt.Printf("    Log: %s\n", logFile)
	fmt.Printf("    Watch: flip deploy -w -s %s -i %s\n", service, img)

	if !watch {
		cmd.Process.Release()
		return
	}

	watchDeploy(service, cmd)
}

func watchDeploy(service string, cmd *exec.Cmd) {
	logFile := deployLogPath(service)
	f, err := os.Open(logFile)
	if err != nil {
		fatal(fmt.Errorf("open log: %w", err))
	}
	defer f.Close()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	done := make(chan error, 1)
	processDone := make(chan struct{})
	go func() {
		done <- cmd.Wait()
		close(processDone)
	}()

	go func() {
		reader := bufio.NewReader(f)
		for {
			line, err := reader.ReadString('\n')
			if line != "" {
				fmt.Print(line)
			}
			if err != nil {
				select {
				case <-processDone:
					return
				case <-time.After(500 * time.Millisecond):
				}
				continue
			}
		}
	}()

	select {
	case err := <-done:
		time.Sleep(1500 * time.Millisecond)
		remaining, _ := io.ReadAll(f)
		if len(remaining) > 0 {
			fmt.Print(string(remaining))
		}
		os.Remove(deployPidPath(service))
		if err != nil {
			fmt.Fprintf(os.Stderr, "\n==> Deploy failed\n")
			os.Exit(1)
		}

	case <-sigCh:
		fmt.Print("\n\nCancel deployment or let it continue in background? [c/b] ")
		signal.Reset(syscall.SIGINT, syscall.SIGTERM)
		var answer string
		fmt.Scanln(&answer)
		answer = strings.TrimSpace(strings.ToLower(answer))

		if answer == "c" || answer == "cancel" {
			fmt.Println("==> Cancelling deployment...")
			cmd.Process.Signal(syscall.SIGTERM)
			cmd.Wait()
			os.Remove(deployPidPath(service))
		} else {
			fmt.Println("==> Deployment continues in background.")
			fmt.Printf("    Watch again: flip deploy -w -s %s -i <image>\n", service)
			cmd.Process.Release()
		}
	}
}

func runDaemon(composeFile, service, img, observeFor string, errorThreshold int, candidateOnly, networkMask bool) {
	duration, err := parseDuration(observeFor)
	if err != nil {
		fatal(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	o, err := orchestrator.New(ctx, composeFile)
	if err != nil {
		fatal(err)
	}

	if err := o.Deploy(ctx, orchestrator.DeployConfig{
		Service:        service,
		Image:          img,
		ObserveSeconds: int(duration.Seconds()),
		ErrorThreshold: errorThreshold,
		CandidateOnly:       candidateOnly,
		NetworkMask:    networkMask,
	}); err != nil {
		fatal(err)
	}
}

func runDeployLs() {
	dir := stateDir()
	entries, err := filepath.Glob(filepath.Join(dir, "deploy-*.pid"))
	if err != nil || len(entries) == 0 {
		fmt.Println("No active deployments.")
		return
	}

	fmt.Printf("%-20s %-8s %s\n", "SERVICE", "PID", "LOG")
	for _, pidFile := range entries {
		base := filepath.Base(pidFile)
		service := strings.TrimPrefix(strings.TrimSuffix(base, ".pid"), "deploy-")

		data, err := os.ReadFile(pidFile)
		if err != nil {
			continue
		}
		pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
		if pid <= 0 {
			continue
		}

		proc, err := os.FindProcess(pid)
		if err != nil {
			continue
		}
		if proc.Signal(syscall.Signal(0)) != nil {
			os.Remove(pidFile)
			continue
		}

		fmt.Printf("%-20s %-8d %s\n", service, pid, deployLogPath(service))
	}
}

func runDeployStop(service string) {
	pidFile := deployPidPath(service)
	data, err := os.ReadFile(pidFile)
	if err != nil {
		fatal(fmt.Errorf("no active deployment for %q", service))
	}

	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	if pid <= 0 {
		os.Remove(pidFile)
		fatal(fmt.Errorf("no active deployment for %q", service))
	}

	proc, err := os.FindProcess(pid)
	if err != nil {
		os.Remove(pidFile)
		fatal(fmt.Errorf("no active deployment for %q", service))
	}

	if proc.Signal(syscall.Signal(0)) != nil {
		os.Remove(pidFile)
		fatal(fmt.Errorf("deployment for %q is no longer running (stale pid)", service))
	}

	fmt.Printf("==> Stopping deployment for %s (pid %d)...\n", service, pid)
	proc.Signal(syscall.SIGTERM)

	doneCh := make(chan struct{})
	go func() {
		proc.Wait()
		close(doneCh)
	}()

	select {
	case <-doneCh:
	case <-time.After(10 * time.Second):
		fmt.Println("  force killing...")
		proc.Kill()
	}

	os.Remove(pidFile)
	fmt.Printf("==> Deployment for %s stopped.\n", service)
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "Error: %v\n", err)
	os.Exit(1)
}
