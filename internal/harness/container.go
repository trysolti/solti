// The session container runner (§7.5): the harness runs the USER's
// container via the docker CLI — `docker run -i --rm`, env from the
// bundle incl. SOLTI_PROMPT, stdin = prompt, workspace volume mounted,
// §6.3 entrypoint/args override applied.

package harness

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
)

// WorkspaceMount is the in-container mount point of the VM workspace dir.
const WorkspaceMount = "/workspace"

// startContainerFn is the container runner seam (tier-2/loop tests swap
// it for a fake host process; production always uses StartContainer).
var startContainerFn = StartContainer

// ContainerConfig describes one session container spawn.
type ContainerConfig struct {
	Name         string
	Image        string
	Entrypoint   []string // §6.3 override (may be empty → image default)
	Args         []string // §6.3 CMD override
	Env          []string // K=V list (incl. SOLTI_PROMPT)
	WorkspaceDir string   // host dir mounted at WorkspaceMount
	Workdir      string   // container working dir (WorkspaceMount)
}

// DockerArgs builds the `docker run` argv (the arg builder is unit
// tested: entrypoint/args override, env, volume, name, image order).
func DockerArgs(c ContainerConfig) []string {
	args := []string{"run", "-i", "--rm", "--name", c.Name}
	for _, e := range c.Env {
		args = append(args, "-e", e)
	}
	if c.WorkspaceDir != "" {
		args = append(args, "-v", c.WorkspaceDir+":"+WorkspaceMount, "-w", WorkspaceMount)
	}
	if len(c.Entrypoint) > 0 {
		// Docker --entrypoint takes ONE value; the rest of the
		// entrypoint array follows the image as leading argv.
		args = append(args, "--entrypoint", c.Entrypoint[0])
	}
	args = append(args, c.Image)
	if len(c.Entrypoint) > 1 {
		args = append(args, c.Entrypoint[1:]...)
	}
	args = append(args, c.Args...)
	return args
}

// Container is one running session container.
type Container struct {
	name   string
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr io.ReadCloser
	// stderrTail keeps the last stderr lines for failure reporting.
	stderrTail *ringTail
	// Test seams (nil in production): when set they replace cmd
	// Wait/Kill so harness loops can run against a fake host process.
	waitFn func() error
	killFn func(ctx context.Context)
}

// StartContainer launches the container; stdout is consumed line by
// line via onLine (tunnel relay + parser), stderr is consumed for log
// callbacks. The returned Container owns stdin for prompt/dispatch
// writes.
func StartContainer(ctx context.Context, cfg ContainerConfig, log *slog.Logger, onLine func(line string)) (*Container, error) {
	if cfg.Image == "" {
		return nil, fmt.Errorf("harness: session image is empty (template.image or the reference agent image)")
	}
	argv := DockerArgs(cfg)
	cmd := exec.CommandContext(ctx, "docker", argv...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("harness: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("harness: stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("harness: stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("harness: docker run: %w", err)
	}
	c := &Container{name: cfg.Name, cmd: cmd, stdin: stdin, stderr: stderr}
	c.stderrTail = &ringTail{lines: make([]string, 0, stderrTailLen)}

	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20) // terminal buffers can be large
		for sc.Scan() {
			onLine(sc.Text())
		}
	}()
	go func() {
		sc := bufio.NewScanner(c.stderr)
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for sc.Scan() {
			// stderr is diagnostics, not transcript: the tail is kept
			// (ring buffer) so a failed docker run reports the real CLI
			// error instead of a bare exit code (live e2e finding).
			c.stderrTail.add(sc.Text())
		}
	}()
	return c, nil
}

// stderrTailLen bounds the retained stderr diagnostic lines.
const stderrTailLen = 20

// ringTail is a fixed-size tail of the most recent lines.
type ringTail struct {
	mu    sync.Mutex
	lines []string
}

func (r *ringTail) add(line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, line)
	if len(r.lines) > stderrTailLen {
		r.lines = r.lines[len(r.lines)-stderrTailLen:]
	}
}

// joined returns the retained lines (empty string when none).
func (r *ringTail) joined() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.lines, "\n")
}

// StderrTail returns the retained stderr diagnostic lines (may be empty).
func (c *Container) StderrTail() string { return c.stderrTail.joined() }

// Stdin returns the container stdin writer (prompt + dispatch writes).
func (c *Container) Stdin() io.Writer { return c.stdin }

// CloseStdin ends the prompt stream (print-mode agents read stdin to
// EOF — pi -p / claude -p / codex exec).
func (c *Container) CloseStdin() error { return c.stdin.Close() }

// Wait blocks until the container exits.
func (c *Container) Wait() error {
	if c.waitFn != nil {
		return c.waitFn()
	}
	return c.cmd.Wait()
}

// Kill force-stops the container (timeout path: killing the docker CLI
// does not stop the container itself).
func (c *Container) Kill(ctx context.Context) {
	if c.killFn != nil {
		c.killFn(ctx)
		return
	}
	if c.name == "" {
		return
	}
	stop := exec.CommandContext(ctx, "docker", "kill", c.name)
	_, _ = stop.CombinedOutput()
}

// DockerLogin authenticates the pull (§3.4 short-lived creds,
// best-effort: public images need no login).
func DockerLogin(ctx context.Context, creds *RegistryPullCreds, log *slog.Logger) {
	if creds == nil {
		return
	}
	args := []string{"login", "-u", creds.Username, "--password-stdin"}
	if creds.Registry != "" {
		args = append(args, creds.Registry)
	}
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdin = strings.NewReader(creds.Password)
	if out, err := cmd.CombinedOutput(); err != nil {
		log.Warn("docker login failed (pull may still succeed for public images)", "err", err, "out", strings.TrimSpace(string(out)))
	}
}
