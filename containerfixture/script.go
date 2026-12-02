package containerfixture

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/redhat-appstudio/segment-bridge.git/scripts"
)

// ScriptCommand runs an unbundled shell test on the host or in the selected
// bridge test image. Unlike a cluster fixture, it needs no Kubernetes service.
// Sources are read-only; the test's private temporary directory stays writable.
func ScriptCommand(t *testing.T, env []string, command string, args ...string) *exec.Cmd {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("shell TLS fixtures require Linux host networking and GNU tools")
	}
	image := os.Getenv("SEGMENT_BRIDGE_TEST_IMAGE")
	if image == "" {
		cmd := exec.Command(command, args...)
		cmd.Env = env
		return cmd
	}
	engine := os.Getenv("SEGMENT_BRIDGE_TEST_CONTAINER_RUNTIME")
	if engine == "" {
		engine = "podman"
		if _, err := exec.LookPath(engine); err != nil {
			engine = "docker"
		}
	}
	root, err := scripts.GetRepoRootDir()
	if err != nil {
		t.Fatal(err)
	}
	workdir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	tempRoot := filepath.Dir(t.TempDir())
	runArgs := []string{"run", "--rm", "--network=host", "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"--volume", root + ":" + root + ":ro,z", "--volume", tempRoot + ":" + tempRoot + ":rw,z", "--workdir", workdir}
	if filepath.Base(engine) == "podman" {
		runArgs = append(runArgs, "--userns=keep-id")
	}
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		runArgs = append(runArgs, "--env", key)
	}
	runArgs = append(runArgs, "--entrypoint", command, image)
	cmd := exec.Command(engine, append(runArgs, args...)...)
	cmd.Env = env
	return cmd
}
