package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/NeosphereInc/agentplane/host"
	"github.com/NeosphereInc/agentplane/profile/export"
	"github.com/NeosphereInc/agentplane/spawn"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out, stderr io.Writer) (runErr error) {
	if len(args) != 0 && args[0] == spawn.WorkerCommand {
		if len(args) != 1 {
			return errors.New("invalid worker invocation")
		}
		return host.RunWorker(ctx)
	}
	if len(args) != 0 && args[0] == "trace-listen" {
		flags := flag.NewFlagSet("trace-listen", flag.ContinueOnError)
		flags.SetOutput(stderr)
		socket := flags.String("socket", "", "Unix socket in a private directory")
		path := flags.String("out", "", "new Perfetto trace file")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 || *socket == "" || *path == "" {
			return errors.New("usage: agent-engine trace-listen -socket PATH -out PATH")
		}
		return export.Listen(ctx, *socket, *path)
	}
	flags := flag.NewFlagSet("agent-engine", flag.ContinueOnError)
	flags.SetOutput(stderr)
	source := flags.String("config", "agent.json", "configuration file or inline JSON object")
	port := flags.Int("port", 8080, "loopback HTTP port (0 selects an available port)")
	showVersion := flags.Bool("version", false, "print the agent-engine version")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if *showVersion {
		_, err := fmt.Fprintln(out, host.Version)
		return err
	}
	if *port < 0 || *port > 65535 {
		return errors.New("port must be between 0 and 65535")
	}
	cfg, err := readConfig(*source)
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	runtime, err := host.Open(ctx, cfg, host.WithWorkerExecutable(exe), host.WithOpenURL(openURL), host.WithTraceLossHandler(func() {
		fmt.Fprintln(stderr, "Worker trace export was incomplete.")
	}))
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, runtime.Close()) }()
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(*port)))
	if err != nil {
		return err
	}
	defer ln.Close()
	server := &http.Server{
		Handler:           runtime.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	if _, err := fmt.Fprintf(out, "Serving model %q at http://%s/v1\nChat: http://%s/\n", runtime.Name(), ln.Addr(), ln.Addr()); err != nil {
		return err
	}
	stopped := make(chan error, 1)
	go func() { stopped <- server.Serve(ln) }()
	select {
	case err := <-stopped:
		return err
	case <-ctx.Done():
		timeout, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(timeout); err != nil {
			server.Close()
			return err
		}
		return nil
	}
}

func readConfig(source string) (host.Config, error) {
	if strings.HasPrefix(strings.TrimSpace(source), "{") {
		return host.LoadConfig(strings.NewReader(source))
	}
	f, err := os.Open(source)
	if err != nil {
		return host.Config{}, err
	}
	defer f.Close()
	return host.LoadConfig(f)
}

// openURL reports launcher failures while consent is pending. Some desktop
// launchers wait for the user's browser to exit; cancellation releases our
// waiter and leaves the browser running.
func openURL(ctx context.Context, target string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var opener string
	switch runtime.GOOS {
	case "darwin":
		opener = "open"
	case "linux":
		opener = "xdg-open"
	default:
		return errors.New("no desktop browser opener on this platform")
	}
	cmd := exec.Command(opener, target)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("launch desktop browser: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case err := <-exited:
		if err != nil {
			return fmt.Errorf("launch desktop browser: %w", err)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
