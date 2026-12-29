package harness

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDockerArgsEntrypointOverride(t *testing.T) {
	args := DockerArgs(ContainerConfig{
		Name:         "solti-abc123",
		Image:        "ghcr.io/solti-oss/agent-image:1.5.2",
		Entrypoint:   []string{"claude", "-p", "--output-format", "stream-json"},
		Args:         []string{"--dangerously-skip-permissions"},
		Env:          []string{"SOLTI_PROMPT=hi", "FOO=bar"},
		WorkspaceDir: "/run/solti/workspace",
	})
	want := strings.Join([]string{
		"run", "-i", "--rm", "--name", "solti-abc123",
		"-e", "SOLTI_PROMPT=hi", "-e", "FOO=bar",
		"-v", "/run/solti/workspace:/workspace", "-w", "/workspace",
		"--entrypoint", "claude",
		"ghcr.io/solti-oss/agent-image:1.5.2",
		"-p", "--output-format", "stream-json",
		"--dangerously-skip-permissions",
	}, " ")
	if got := strings.Join(args, " "); got != want {
		t.Fatalf("docker args:\n got %s\nwant %s", got, want)
	}
}

func TestDockerArgsNoEntrypoint(t *testing.T) {
	// No override → the image's own ENTRYPOINT runs; args follow.
	args := DockerArgs(ContainerConfig{
		Name: "solti-x", Image: "alpine:3", Args: []string{"echo", "hi"},
	})
	want := strings.Join([]string{"run", "-i", "--rm", "--name", "solti-x", "alpine:3", "echo", "hi"}, " ")
	if got := strings.Join(args, " "); got != want {
		t.Fatalf("docker args:\n got %s\nwant %s", got, want)
	}
}

func TestContainerEnvPrompt(t *testing.T) {
	env := containerEnv(SessionSpec{Env: map[string]string{"K": "v", "BAD KEY": "x", "EQ=BAD": "y"}}, "do it")
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "K=v") || !strings.Contains(joined, "SOLTI_PROMPT=do it") {
		t.Fatalf("env wrong: %v", env)
	}
	if strings.Contains(joined, "BAD KEY") || strings.Contains(joined, "EQ=BAD") {
		t.Fatalf("malformed keys must be dropped: %v", env)
	}
}

func TestWorkspaceTarRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"hello.txt":        "hello world",
		"sub/nested.md":    "# nested",
		transcriptFileName: `{"seq":1}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(name)), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	data, err := workspaceTar(dir)
	if err != nil {
		t.Fatalf("workspaceTar: %v", err)
	}
	// chat.jsonl rides its own channel — never in the tarball.
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	raw, _ := io.ReadAll(gz)
	if bytes.Contains(raw, []byte("seq")) {
		t.Fatalf("transcript leaked into workspace tarball")
	}

	out := t.TempDir()
	if err := workspaceUntar(out, data); err != nil {
		t.Fatalf("workspaceUntar: %v", err)
	}
	for name, body := range files {
		if name == transcriptFileName {
			continue
		}
		got, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(name)))
		if err != nil {
			t.Fatalf("restore %s: %v", name, err)
		}
		if string(got) != body {
			t.Fatalf("restore %s = %q, want %q", name, got, body)
		}
	}
}

func TestWorkspaceUntarRefusesTraversal(t *testing.T) {
	// Hand-built malicious archive: an entry named ../../etc/evil.
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{Name: "../../etc/evil", Typeflag: tar.TypeReg, Size: 5, Mode: 0o644}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("owned")); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	gz.Close()
	if err := workspaceUntar(t.TempDir(), buf.Bytes()); err == nil {
		t.Fatalf("traversal entry must be refused")
	}
}
